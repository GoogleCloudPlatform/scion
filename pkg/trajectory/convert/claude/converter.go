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
package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"path"
	"path/filepath"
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

	// syntheticModel is Claude Code's placeholder model name for non-LLM
	// synthetic messages, which must be dropped.
	syntheticModel = "<synthetic>"
)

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

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if err := c.convertFile(ctx, f, in.HarnessVersion, forceUnverified, emit); err != nil {
			return err
		}
	}
	return nil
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

// usageAgg holds the collapsed max-per-channel usage state for one dedupe key.
type usageAgg struct {
	rec telemetrycontract.UsageRecordInput
}

type toolCallState struct {
	call      atifv18.ToolCall
	hasResult bool
	result    atifv18.ObservationResult
}

type turnState struct {
	msgID      string
	timestamp  string
	modelName  string
	textParts  []string
	reasonPart []string
	toolCalls  []*toolCallState
	extra      map[string]any
	usageKeys  []string // dedupe keys associated with this turn (usually 1, >1 for iterations)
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

	stepID int

	// Bounded working set for streaming turn bundling.
	openTurns      []*turnState
	turnByMsgID    map[string]*turnState
	pendingCalls   map[string]*toolCallState
	completedCalls map[string]struct{}
	seenEventUUIDs map[string]struct{}

	// Compact per-dedupe-key usage table (~200 B per API call) emitted in
	// deterministic order of first appearance.
	usageOrder []string
	usageByKey map[string]*usageAgg

	// Counters for session_meta.stats.
	linesRead            int
	parseErrors          int
	firstParseError      string
	partialTrailingLines int
	skippedSidechain     int
	droppedSynthetic     int
	compactionEvents     int
	apiErrorEvents       int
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

func (c *Converter) convertFile(ctx context.Context, f convert.File, harnessVersion string, forceUnverified bool, emit func(convert.Record) error) error {
	isSub, pathParent, pathSubID := parseClaudePath(f.NativeRelativePath)

	st := &fileState{
		relPath:         f.NativeRelativePath,
		isSubagent:      isSub,
		subagentID:      pathSubID,
		parentSessionID: pathParent,
		agentVersion:    harnessVersion,
		forceUnverified: forceUnverified,
		turnByMsgID:     make(map[string]*turnState),
		pendingCalls:    make(map[string]*toolCallState),
		completedCalls:  make(map[string]struct{}),
		seenEventUUIDs:  make(map[string]struct{}),
		usageByKey:      make(map[string]*usageAgg),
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

	// Flush all remaining open turns.
	if err := st.flushAllTurns(emit); err != nil {
		return err
	}

	// Emit deduplicated usage records in deterministic order of first appearance.
	for _, key := range st.usageOrder {
		agg := st.usageByKey[key]
		recCopy := agg.rec
		if err := emit(convert.Record{
			Type:  convert.RecordTypeUsage,
			Usage: &recCopy,
		}); err != nil {
			return err
		}
	}

	// Emit session_meta if the file produced any steps, usage, or parse errors.
	if st.stepID > 0 || len(st.usageOrder) > 0 || st.parseErrors > 0 {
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
			Stats: map[string]any{
				"lines_read":             st.linesRead,
				"steps_emitted":          st.stepID,
				"usage_records_emitted":  len(st.usageOrder),
				"partial_trailing_lines": st.partialTrailingLines,
				"skipped_sidechain":      st.skippedSidechain,
				"dropped_synthetic":      st.droppedSynthetic,
				"compaction_events":      st.compactionEvents,
				"api_error_events":       st.apiErrorEvents,
			},
		}
		if st.parseErrors > 0 {
			meta.ParseError = &convert.ParseErrorStats{
				Count:      st.parseErrors,
				FirstError: st.firstParseError,
			}
		}
		if err := emit(convert.Record{
			Type:        convert.RecordTypeSessionMeta,
			SessionMeta: meta,
		}); err != nil {
			return err
		}
	}

	return nil
}

func (st *fileState) recordParseError(msg string) {
	st.parseErrors++
	if st.firstParseError == "" {
		st.firstParseError = msg
	}
}

func (st *fileState) processEvent(ev *rawEvent, emit func(convert.Record) error) error {
	// Deduplicate exact replayed event UUIDs (Harbor claude_code.py:1347-1359).
	if ev.UUID != "" {
		if _, dup := st.seenEventUUIDs[ev.UUID]; dup {
			return nil
		}
		st.seenEventUUIDs[ev.UUID] = struct{}{}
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
			st.stepID++
			step := &atifv18.Step{
				StepID:          st.stepID,
				Timestamp:       optStrPtr(normalizeTimestamp(ev.Timestamp)),
				Source:          "system",
				Message:         atifv18.TextMessage(ev.Summary),
				IsCopiedContext: &copied,
			}
			return emit(convert.Record{
				Type:      convert.RecordTypeATIFStep,
				SessionID: st.sessionID,
				ATIFStep:  step,
			})
		}
		return nil
	}

	// Handle standalone API error lines.
	isAPIError := ev.IsAPIErrorMessage || ev.Type == "api_error" || hasNonNullJSON(ev.Error)
	if isAPIError && ev.Type != "assistant" {
		st.apiErrorEvents++
		st.recordAPIErrorUsage(ev)
		return nil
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
	if msg.Model == syntheticModel {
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
	usageKeys := st.recordAssistantUsage(ev, isAPIError)

	// Extract text, reasoning, and tool_use blocks (Harbor claude_code.py:993-1076).
	text, reasoning, toolBlocks := extractAssistantContent(msg.Content)

	// Skip empty non-tool assistant lines (e.g. pure API error stub without content).
	if text == "" && reasoning == "" && len(toolBlocks) == 0 && len(usageKeys) == 0 {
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

	if text != "" {
		turn.textParts = append(turn.textParts, text)
	}
	if reasoning != "" {
		turn.reasonPart = append(turn.reasonPart, reasoning)
	}
	for _, uk := range usageKeys {
		if !containsString(turn.usageKeys, uk) {
			turn.usageKeys = append(turn.usageKeys, uk)
		}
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
		if _, done := st.completedCalls[callID]; done {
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
		if err := json.Unmarshal(raw, &blocks); err != nil {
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
				formatted := formatToolResult(m, ev.ToolUseResult)
				if tc, ok := st.pendingCalls[callID]; ok && callID != "" {
					delete(st.pendingCalls, callID)
					st.completedCalls[callID] = struct{}{}
					cid := callID
					tc.hasResult = true
					tc.result = atifv18.ObservationResult{
						SourceCallID: &cid,
					}
					if formatted != "" {
						mc := atifv18.TextMessage(formatted)
						tc.result.Content = &mc
					}
					if isErr, ok := m["is_error"]; ok && isErr != nil {
						tc.result.Extra = map[string]any{"tool_result_is_error": isErr}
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
	st.stepID++
	extra := map[string]any{
		"scion": map[string]any{
			"scion_input_channel": "unknown",
		},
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
		StepID:          st.stepID,
		Timestamp:       optStrPtr(normalizeTimestamp(ev.Timestamp)),
		Source:          "user",
		Message:         atifv18.TextMessage(text),
		IsCopiedContext: copiedPtr,
		Extra:           extra,
	}
	return emit(convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: st.sessionID,
		ATIFStep:  step,
	})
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

	st.stepID++
	llmCalls := 1
	if len(turn.usageKeys) > 1 {
		llmCalls = len(turn.usageKeys)
	}

	step := &atifv18.Step{
		StepID:       st.stepID,
		Timestamp:    optStrPtr(turn.timestamp),
		Source:       "agent",
		ModelName:    optStrPtr(turn.modelName),
		Message:      atifv18.TextMessage(strings.Join(turn.textParts, "\n\n")),
		LLMCallCount: &llmCalls,
		Extra:        turn.extra,
	}
	if len(turn.reasonPart) > 0 {
		r := strings.Join(turn.reasonPart, "\n\n")
		step.ReasoningContent = &r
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

	if metrics := st.buildStepMetrics(turn.usageKeys); metrics != nil {
		step.Metrics = metrics
	}

	return emit(convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: st.sessionID,
		ATIFStep:  step,
	})
}

func (st *fileState) recordAssistantUsage(ev *rawEvent, isAPIError bool) []string {
	msg := ev.Message
	reqID := firstNonEmpty(ev.RequestID, msg.RequestID)
	baseKey := buildDedupeKey(msg.ID, reqID, st.sessionID, ev.UUID)
	eventTS := normalizeTimestamp(ev.Timestamp)
	if eventTS == "" {
		eventTS = time.Unix(0, 0).UTC().Format(time.RFC3339)
	}
	status := telemetrycontract.UsageRecordStatusOK
	if isAPIError {
		status = telemetrycontract.UsageRecordStatusError
	}

	usage := msg.Usage
	if usage == nil {
		if isAPIError {
			st.mergeUsage(baseKey, telemetrycontract.UsageRecordInput{
				SessionID:          st.sessionID,
				NativeRequestIDRaw: reqID,
				DedupeKey:          baseKey,
				EventTS:            eventTS,
				Model:              msg.Model,
				ModelSource:        modelSourceFor(msg.Model),
				ServiceTier:        firstNonEmpty(msg.Speed, ev.Speed),
				Status:             status,
				Calls:              1,
				TokenStatus:        st.effectiveTokenStatus(telemetrycontract.TokenStatusNotReported),
				IsSubagent:         st.isSubagent,
				SubagentID:         st.subagentID,
			})
			return []string{baseKey}
		}
		return nil
	}

	// Expand usage.iterations when present (design §5.3).
	if len(usage.Iterations) > 0 {
		keys := make([]string, 0, len(usage.Iterations))
		for idx, iter := range usage.Iterations {
			iterModel := firstNonEmpty(iter.Model, msg.Model)
			if iterModel == syntheticModel {
				continue
			}
			iterKey := fmt.Sprintf("%s:iter:%d", baseKey, idx+1)
			tier := firstNonEmpty(iter.ServiceTier, iter.Speed, usage.ServiceTier, usage.Speed, msg.Speed, ev.Speed)
			rec := telemetrycontract.UsageRecordInput{
				SessionID:          st.sessionID,
				NativeRequestIDRaw: reqID,
				DedupeKey:          iterKey,
				EventTS:            eventTS,
				Model:              iterModel,
				ModelSource:        modelSourceFor(iterModel),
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
			st.mergeUsage(iterKey, rec)
			keys = append(keys, iterKey)
		}
		return keys
	}

	tier := firstNonEmpty(usage.ServiceTier, usage.Speed, msg.Speed, ev.Speed)
	costPtr := ev.CostUSD
	if costPtr == nil {
		costPtr = msg.CostUSD
	}
	rec := telemetrycontract.UsageRecordInput{
		SessionID:          st.sessionID,
		NativeRequestIDRaw: reqID,
		DedupeKey:          baseKey,
		EventTS:            eventTS,
		Model:              msg.Model,
		ModelSource:        modelSourceFor(msg.Model),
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
	st.mergeUsage(baseKey, rec)
	return []string{baseKey}
}

func (st *fileState) recordAPIErrorUsage(ev *rawEvent) {
	reqID := ev.RequestID
	msgID := ""
	model := ""
	if ev.Message != nil {
		msgID = ev.Message.ID
		model = ev.Message.Model
		reqID = firstNonEmpty(reqID, ev.Message.RequestID)
	}
	if model == syntheticModel {
		return
	}
	key := buildDedupeKey(msgID, reqID, st.sessionID, ev.UUID)
	eventTS := normalizeTimestamp(ev.Timestamp)
	if eventTS == "" {
		eventTS = time.Unix(0, 0).UTC().Format(time.RFC3339)
	}
	rec := telemetrycontract.UsageRecordInput{
		SessionID:          st.sessionID,
		NativeRequestIDRaw: reqID,
		DedupeKey:          key,
		EventTS:            eventTS,
		Model:              model,
		ModelSource:        modelSourceFor(model),
		ServiceTier:        ev.Speed,
		Status:             telemetrycontract.UsageRecordStatusError,
		Calls:              1,
		TokenStatus:        st.effectiveTokenStatus(telemetrycontract.TokenStatusNotReported),
		IsSubagent:         st.isSubagent,
		SubagentID:         st.subagentID,
	}
	applyCost(&rec, ev.CostUSD)
	st.mergeUsage(key, rec)
}

func (st *fileState) effectiveTokenStatus(base string) string {
	if st.forceUnverified {
		return telemetrycontract.TokenStatusUnverified
	}
	return base
}

func (st *fileState) mergeUsage(key string, next telemetrycontract.UsageRecordInput) {
	existing, ok := st.usageByKey[key]
	if !ok {
		st.usageOrder = append(st.usageOrder, key)
		st.usageByKey[key] = &usageAgg{rec: next}
		return
	}
	dst := &existing.rec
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
	if dst.ServiceTier == "" && next.ServiceTier != "" {
		dst.ServiceTier = next.ServiceTier
	}
	if dst.NativeRequestIDRaw == "" && next.NativeRequestIDRaw != "" {
		dst.NativeRequestIDRaw = next.NativeRequestIDRaw
	}
	if next.Status == telemetrycontract.UsageRecordStatusError {
		dst.Status = telemetrycontract.UsageRecordStatusError
	}
}

func (st *fileState) buildStepMetrics(usageKeys []string) *atifv18.Metrics {
	if len(usageKeys) == 0 {
		return nil
	}
	var (
		sumInput, sumOutput, sumCacheRead, sumCacheWrite int64
		hasInput, hasOutput, hasCacheRead, hasCacheWrite bool
		sumCacheWrite1h                                  int64
		hasCacheWrite1h                                  bool
		sumCostMicros                                    int64
		hasCost                                          bool
		allHaveCost                                      = true
	)

	firstAgg := st.usageByKey[usageKeys[0]]
	for _, k := range usageKeys {
		agg, ok := st.usageByKey[k]
		if !ok {
			continue
		}
		r := &agg.rec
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

	if !hasInput && !hasOutput && !hasCacheRead && !hasCacheWrite && !hasCost {
		return nil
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
	if firstAgg != nil {
		r := &firstAgg.rec
		if r.InputDerivation != "" {
			scionExtra["input_derivation"] = r.InputDerivation
		}
		if r.TokenStatus != "" {
			scionExtra["token_status"] = r.TokenStatus
		}
		if r.ServiceTier != "" {
			scionExtra["service_tier"] = r.ServiceTier
		}
		if r.DedupeKey != "" {
			scionExtra["dedupe_key"] = r.DedupeKey
		}
		if r.NativeRequestIDRaw != "" {
			scionExtra["native_request_id"] = telemetrycontract.NativeRequestIDHash(
				telemetrycontract.ClaudeRequestIDScope,
				telemetrycontract.ClaudeRequestIDEvent,
				r.NativeRequestIDRaw,
			)
		}
	}
	if len(scionExtra) > 0 {
		m.Extra = map[string]any{"scion": scionExtra}
	}
	return m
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

func extractAssistantContent(raw json.RawMessage) (text, reasoning string, toolBlocks []map[string]any) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s), "", nil
		}
		return "", "", nil
	}
	if trimmed[0] != '[' {
		return "", "", nil
	}

	var blocks []any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&blocks); err != nil {
		return "", "", nil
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
	return strings.Join(textParts, "\n\n"), strings.Join(reasonParts, "\n\n"), toolBlocks
}

func formatToolResult(block map[string]any, toolUseResult map[string]any) string {
	var parts []string
	switch v := block["content"].(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			parts = append(parts, strings.TrimSpace(v))
		}
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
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
	return strings.Join(parts, "\n")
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

func modelSourceFor(model string) string {
	if model != "" {
		return telemetrycontract.ModelSourceEvent
	}
	return telemetrycontract.ModelSourceUnknown
}

func normalizeTimestamp(ts string) string {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return ts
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
