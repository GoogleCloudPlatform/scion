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
// Memory and deduplication trade-offs:
//   - Windowed per-file state stays O(1) / flat regardless of transcript size:
//     streaming usage deduplication keeps a FIFO window of maxRecentUsageKeys
//     (256) distinct base keys, open unresolved turns are capped at
//     maxOpenTurns (64), and event UUID / completed tool_call sets each use a
//     bounded FIFO ring set of 4096 entries.
//   - Run-wide deduplication sets (emittedDedupeKeys and emittedATIFBaseKeys)
//     are O(requests) using fixed 16-byte SHA-256 prefix keys: roughly 59 B
//     per distinct request (~100 MiB at the 2 GiB raw transcript cap), well
//     within the converter job's 768 MiB GOMEMLIMIT.
//   - Cross-file, cross-generation, and post-eviction (>256 API calls apart)
//     deduplication is first-seen wins, not max.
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

	// Run-scoped state shared across all files and generations:
	// - stepIDBySession keeps step_id strictly increasing per session across generations.
	// - lastValidatedStepID tracks the last emitted step_id per session for the emit choke point.
	// - emittedDedupeKeys guarantees run-wide dedupe_key uniqueness using fixed 16-byte hashes (O(requests)).
	// - baseKeyFlags tracks run-wide base-key supersession for usage (preventing
	//   aggregate+iterations double counting across generations/files/evictions)
	//   and prevents reopened turns from double-counting ATIF step metrics.
	// - sessions / sessionOrder aggregate session_meta run-wide so each session_id
	//   emits exactly one session_meta with combined stats across files and generations.
	explicitVer := capIdentifier(in.HarnessVersion, maxIdentifierBytes)
	runState := &runSharedState{
		explicitHarnessVersion: explicitVer,
		explicitForceUnverif:   !IsTestedHarnessVersion(in.HarnessVersion),
		stepIDBySession:        make(map[string]int),
		lastValidatedStepID:    make(map[string]int),
		emittedDedupeKeys:      make(map[[16]byte]struct{}),
		baseKeyFlags:           make(map[[16]byte]uint8),
		sessions:               make(map[string]*sessionSummary),
	}

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Reader == nil {
			continue
		}
		if err := c.convertFile(ctx, f, runState, emit); err != nil {
			return err
		}
	}

	// Emit exactly one aggregated session_meta per session_id touched in this
	// run (including zero-step sessions) in deterministic first-seen order.
	for _, sid := range runState.sessionOrder {
		sess := runState.sessions[sid]
		if sess == nil {
			continue
		}
		if err := emitSessionMetaSummary(sess, runState.firstTranscriptVersion, emit); err != nil {
			return err
		}
	}
	return nil
}

const (
	baseKeyUsageEmitted uint8 = 1 << 0
	baseKeyATIFEmitted  uint8 = 1 << 1
)

type runSharedState struct {
	explicitHarnessVersion string
	explicitForceUnverif   bool
	firstTranscriptVersion string
	stepIDBySession        map[string]int
	lastValidatedStepID    map[string]int
	emittedDedupeKeys      map[[16]byte]struct{}
	baseKeyFlags           map[[16]byte]uint8
	sessionOrder           []string
	sessions               map[string]*sessionSummary
}

func (r *runSharedState) ensureSession(sid, relPath string, isSub bool, parentSID, subID string) *sessionSummary {
	if existing, ok := r.sessions[sid]; ok {
		return existing
	}
	sess := &sessionSummary{
		sessionID:          sid,
		nativeRelativePath: relPath,
		isSubagent:         isSub,
		parentSessionID:    parentSID,
		subagentID:         subID,
		agentVersion:       r.explicitHarnessVersion,
	}
	r.sessions[sid] = sess
	r.sessionOrder = append(r.sessionOrder, sid)
	return sess
}

func mergeSessionCounters(dst, src *sessionSummary) {
	if dst == nil || src == nil || dst == src {
		return
	}
	dst.linesRead += src.linesRead
	dst.stepsEmitted += src.stepsEmitted
	dst.usageEmitted += src.usageEmitted
	dst.parseErrors += src.parseErrors
	if dst.firstParseError == "" && src.firstParseError != "" {
		dst.firstParseError = src.firstParseError
	}
	dst.partialTrailingLines += src.partialTrailingLines
	dst.skippedSidechain += src.skippedSidechain
	dst.droppedSynthetic += src.droppedSynthetic
	dst.compactionEvents += src.compactionEvents
	dst.apiErrorEvents += src.apiErrorEvents
	dst.duplicateUsageSkipped += src.duplicateUsageSkipped
	dst.degradedRecords += src.degradedRecords
	if dst.agentVersion == "" && src.agentVersion != "" {
		dst.agentVersion = src.agentVersion
	}
	if dst.defaultModel == "" && src.defaultModel != "" {
		dst.defaultModel = src.defaultModel
	}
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

// rawEventJSON is the type-tolerant wire shape of a Claude Code JSONL line.
// Loosely typed fields (such as toolUseResult, which Claude writes as an
// object, string, or array depending on tool outcome, or message/usage) are
// decoded as json.RawMessage and inspected only when they have the expected
// JSON shape, while scalar fields use flex* decoders so type mismatches on
// optional fields never turn a valid transcript line into a parse error.
type rawEventJSON struct {
	Type              flexString      `json:"type"`
	Subtype           flexString      `json:"subtype"`
	UUID              flexString      `json:"uuid"`
	SessionID         flexString      `json:"sessionId"`
	AgentID           flexString      `json:"agentId"`
	Version           flexString      `json:"version"`
	Timestamp         flexString      `json:"timestamp"`
	CWD               flexString      `json:"cwd"`
	GitBranch         flexString      `json:"gitBranch"`
	RequestID         flexString      `json:"requestId"`
	Speed             flexString      `json:"speed"`
	CostUSD           flexFloat64Ptr  `json:"costUSD"`
	IsSidechain       flexBool        `json:"isSidechain"`
	IsCompactSummary  flexBool        `json:"isCompactSummary"`
	IsAPIErrorMessage flexBool        `json:"isApiErrorMessage"`
	Error             json.RawMessage `json:"error"`
	Summary           flexString      `json:"summary"`
	UserType          flexString      `json:"userType"`
	Message           json.RawMessage `json:"message"`
	ToolUseResult     json.RawMessage `json:"toolUseResult"`
}

type rawMessageJSON struct {
	ID           flexString      `json:"id"`
	Role         flexString      `json:"role"`
	Model        flexString      `json:"model"`
	StopReason   flexString      `json:"stop_reason"`
	StopSequence flexString      `json:"stop_sequence"`
	RequestID    flexString      `json:"requestId"`
	Speed        flexString      `json:"speed"`
	CostUSD      flexFloat64Ptr  `json:"costUSD"`
	Content      json.RawMessage `json:"content"`
	Usage        json.RawMessage `json:"usage"`
}

type rawUsageJSON struct {
	InputTokens              flexInt64Ptr    `json:"input_tokens"`
	OutputTokens             flexInt64Ptr    `json:"output_tokens"`
	CacheReadInputTokens     flexInt64Ptr    `json:"cache_read_input_tokens"`
	CacheCreationInputTokens flexInt64Ptr    `json:"cache_creation_input_tokens"`
	CacheCreation            json.RawMessage `json:"cache_creation"`
	ServiceTier              flexString      `json:"service_tier"`
	Speed                    flexString      `json:"speed"`
	Iterations               json.RawMessage `json:"iterations"`
}

type rawCacheCreationJSON struct {
	Ephemeral5mInputTokens flexInt64Ptr `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens flexInt64Ptr `json:"ephemeral_1h_input_tokens"`
}

type rawUsageIterItemJSON struct {
	Type                     flexString      `json:"type"`
	Model                    flexString      `json:"model"`
	InputTokens              flexInt64Ptr    `json:"input_tokens"`
	OutputTokens             flexInt64Ptr    `json:"output_tokens"`
	CacheReadInputTokens     flexInt64Ptr    `json:"cache_read_input_tokens"`
	CacheCreationInputTokens flexInt64Ptr    `json:"cache_creation_input_tokens"`
	CacheCreation            json.RawMessage `json:"cache_creation"`
	ServiceTier              flexString      `json:"service_tier"`
	Speed                    flexString      `json:"speed"`
	CostUSD                  flexFloat64Ptr  `json:"costUSD"`
}

func decodeRawEvent(trimmed []byte) (rawEvent, error) {
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rawEvent{}, fmt.Errorf("expected JSON object")
	}
	var wire rawEventJSON
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return rawEvent{}, err
	}
	ev := rawEvent{
		Type:              string(wire.Type),
		Subtype:           string(wire.Subtype),
		UUID:              string(wire.UUID),
		SessionID:         string(wire.SessionID),
		AgentID:           string(wire.AgentID),
		Version:           string(wire.Version),
		Timestamp:         string(wire.Timestamp),
		CWD:               string(wire.CWD),
		GitBranch:         string(wire.GitBranch),
		RequestID:         string(wire.RequestID),
		Speed:             string(wire.Speed),
		CostUSD:           wire.CostUSD.val,
		IsSidechain:       bool(wire.IsSidechain),
		IsCompactSummary:  bool(wire.IsCompactSummary),
		IsAPIErrorMessage: bool(wire.IsAPIErrorMessage),
		Error:             wire.Error,
		Summary:           string(wire.Summary),
		UserType:          string(wire.UserType),
		ToolUseResult:     wire.ToolUseResult,
	}
	var msgWire rawMessageJSON
	if decodeJSONObjectIfObject(wire.Message, &msgWire) {
		msg := &rawMessage{
			ID:           string(msgWire.ID),
			Role:         string(msgWire.Role),
			Model:        string(msgWire.Model),
			StopReason:   string(msgWire.StopReason),
			StopSequence: string(msgWire.StopSequence),
			RequestID:    string(msgWire.RequestID),
			Speed:        string(msgWire.Speed),
			CostUSD:      msgWire.CostUSD.val,
			Content:      msgWire.Content,
		}
		var usageWire rawUsageJSON
		if decodeJSONObjectIfObject(msgWire.Usage, &usageWire) {
			u := &rawUsage{
				InputTokens:              usageWire.InputTokens.val,
				OutputTokens:             usageWire.OutputTokens.val,
				CacheReadInputTokens:     usageWire.CacheReadInputTokens.val,
				CacheCreationInputTokens: usageWire.CacheCreationInputTokens.val,
				ServiceTier:              string(usageWire.ServiceTier),
				Speed:                    string(usageWire.Speed),
			}
			var ccWire rawCacheCreationJSON
			if decodeJSONObjectIfObject(usageWire.CacheCreation, &ccWire) {
				u.CacheCreation = &rawCacheCreation{
					Ephemeral5mInputTokens: ccWire.Ephemeral5mInputTokens.val,
					Ephemeral1hInputTokens: ccWire.Ephemeral1hInputTokens.val,
				}
			}
			var rawIters []json.RawMessage
			if decodeJSONArrayIfArray(usageWire.Iterations, &rawIters) {
				for _, ri := range rawIters {
					var itWire rawUsageIterItemJSON
					if !decodeJSONObjectIfObject(ri, &itWire) {
						continue
					}
					it := rawUsageIterItem{
						Type:                     string(itWire.Type),
						Model:                    string(itWire.Model),
						InputTokens:              itWire.InputTokens.val,
						OutputTokens:             itWire.OutputTokens.val,
						CacheReadInputTokens:     itWire.CacheReadInputTokens.val,
						CacheCreationInputTokens: itWire.CacheCreationInputTokens.val,
						ServiceTier:              string(itWire.ServiceTier),
						Speed:                    string(itWire.Speed),
						CostUSD:                  itWire.CostUSD.val,
					}
					var itCC rawCacheCreationJSON
					if decodeJSONObjectIfObject(itWire.CacheCreation, &itCC) {
						it.CacheCreation = &rawCacheCreation{
							Ephemeral5mInputTokens: itCC.Ephemeral5mInputTokens.val,
							Ephemeral1hInputTokens: itCC.Ephemeral1hInputTokens.val,
						}
					}
					u.Iterations = append(u.Iterations, it)
				}
			}
			msg.Usage = u
		}
		ev.Message = msg
	}
	return ev, nil
}

// rawEvent is the minimal top-level JSON structure of a Claude Code JSONL line.
type rawEvent struct {
	Type              string
	Subtype           string
	UUID              string
	SessionID         string
	AgentID           string
	Version           string
	Timestamp         string
	CWD               string
	GitBranch         string
	RequestID         string
	Speed             string
	CostUSD           *float64
	IsSidechain       bool
	IsCompactSummary  bool
	IsAPIErrorMessage bool
	Error             json.RawMessage
	Summary           string
	UserType          string
	Message           *rawMessage
	ToolUseResult     json.RawMessage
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
	msgID              string
	timestamp          string
	modelName          string
	textParts          []string
	textBytes          int
	reasonPart         []string
	reasonBytes        int
	toolCalls          []*toolCallState
	truncatedToolCalls int
	extra              map[string]any
	usageBaseKeys      []string
	truncated          bool
}

type sessionSummary struct {
	sessionID             string
	nativeRelativePath    string
	isSubagent            bool
	parentSessionID       string
	subagentID            string
	agentVersion          string
	defaultModel          string
	linesRead             int
	stepsEmitted          int
	usageEmitted          int
	parseErrors           int
	firstParseError       string
	partialTrailingLines  int
	skippedSidechain      int
	droppedSynthetic      int
	compactionEvents      int
	apiErrorEvents        int
	duplicateUsageSkipped int
	degradedRecords       int
}

type fileState struct {
	relPath             string
	fileTag             string
	isSubagent          bool
	subagentID          string
	parentSessionID     string
	sessionID           string
	hasSessionFromEvent bool

	run                *runSharedState
	idlessErrorOrdinal int

	// curSession points either to a pending per-file default sessionSummary
	// (before any event in this file carries a sessionId) or directly to the
	// run-wide runState.sessions[sessionID] entry once bound.
	curSession *sessionSummary

	// Bounded working sets for streaming conversion.
	openTurns      []*turnState
	turnByMsgID    map[string]*turnState
	pendingCalls   map[string]*toolCallState
	completedCalls *boundedSet
	seenEventUUIDs *boundedSet

	// Bounded FIFO window of recent base usage entries (maxRecentUsageKeys).
	usageFIFO  []string
	usageByKey map[string]*baseUsageEntry
}

func parseClaudePath(relPath string) (isSubagent bool, parentSessionID, subagentID string) {
	norm := filepath.ToSlash(relPath)
	parts := strings.Split(norm, "/")
	base := strings.TrimSuffix(path.Base(norm), ".jsonl")
	for i := 0; i < len(parts); i++ {
		if parts[i] == "subagents" && i > 0 {
			parent := capIdentifier(parts[i-1], maxIdentifierBytes)
			aid := capIdentifier(strings.TrimPrefix(base, "agent-"), maxIdentifierBytes)
			return true, parent, aid
		}
	}
	return false, capIdentifier(base, maxIdentifierBytes), ""
}

func (c *Converter) convertFile(ctx context.Context, f convert.File, runState *runSharedState, emit func(convert.Record) error) error {
	isSub, pathParent, pathSubID := parseClaudePath(f.NativeRelativePath)

	initSID := pathParent
	if isSub {
		initSID = fmt.Sprintf("%s:subagent:%s", pathParent, pathSubID)
	}
	// Hold a pending local session summary until an event binds the real
	// sessionId (or EOF is reached on a file with no sessionId events) so we
	// never register a spurious filename-derived session_id in runState.
	pendingSess := &sessionSummary{
		sessionID:          initSID,
		nativeRelativePath: f.NativeRelativePath,
		isSubagent:         isSub,
		parentSessionID:    pathParent,
		subagentID:         pathSubID,
		agentVersion:       runState.explicitHarnessVersion,
	}

	st := &fileState{
		relPath:         f.NativeRelativePath,
		fileTag:         sha256Hex16(fmt.Sprintf("%s#%d", f.NativeRelativePath, f.Generation)),
		isSubagent:      isSub,
		subagentID:      pathSubID,
		parentSessionID: pathParent,
		sessionID:       initSID,
		run:             runState,
		curSession:      pendingSess,
		turnByMsgID:     make(map[string]*turnState),
		pendingCalls:    make(map[string]*toolCallState),
		completedCalls:  newBoundedSet(maxCompletedCalls),
		seenEventUUIDs:  newBoundedSet(maxSeenUUIDs),
		usageByKey:      make(map[string]*baseUsageEntry, maxRecentUsageKeys),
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
				st.curSession.partialTrailingLines++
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
		st.curSession.linesRead++

		ev, err := decodeRawEvent(trimmed)
		if err != nil {
			st.recordParseError(fmt.Sprintf("line %d: %v", st.curSession.linesRead, err))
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

	// If no event in this file ever carried a sessionId (e.g. empty or
	// corrupt-only file), fold the pending filename-derived summary into
	// runState so a zero-step session_meta is still emitted.
	if !st.hasSessionFromEvent {
		target := runState.ensureSession(st.sessionID, st.relPath, st.isSubagent, st.parentSessionID, st.subagentID)
		mergeSessionCounters(target, st.curSession)
		st.curSession = target
	}

	return nil
}

func emitSessionMetaSummary(sess *sessionSummary, firstTranscriptVersion string, emit func(convert.Record) error) error {
	ver := sess.agentVersion
	if ver == "" {
		ver = firstTranscriptVersion
	}
	if ver == "" {
		ver = "unknown"
	}
	var modelPtr *string
	if sess.defaultModel != "" {
		m := sess.defaultModel
		modelPtr = &m
	}
	var parentPtr *string
	if sess.isSubagent && sess.parentSessionID != "" {
		p := sess.parentSessionID
		parentPtr = &p
	}
	stats := map[string]any{
		"lines_read":              sess.linesRead,
		"steps_emitted":           sess.stepsEmitted,
		"usage_records_emitted":   sess.usageEmitted,
		"partial_trailing_lines":  sess.partialTrailingLines,
		"skipped_sidechain":       sess.skippedSidechain,
		"dropped_synthetic":       sess.droppedSynthetic,
		"compaction_events":       sess.compactionEvents,
		"api_error_events":        sess.apiErrorEvents,
		"duplicate_usage_skipped": sess.duplicateUsageSkipped,
	}
	if sess.degradedRecords > 0 {
		stats["degraded_records"] = sess.degradedRecords
	}
	if sess.parseErrors > 0 {
		stats["parse_error"] = map[string]any{
			"count":       sess.parseErrors,
			"first_error": truncateRunes(sess.firstParseError, 256),
		}
	}
	meta := &convert.SessionMeta{
		SessionID:          sess.sessionID,
		NativeRelativePath: sess.nativeRelativePath,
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
		IsSubagent:      sess.isSubagent,
		ParentSessionID: parentPtr,
		Stats:           stats,
	}
	return emitSessionMetaRecord(convert.Record{
		Type:        convert.RecordTypeSessionMeta,
		SessionMeta: meta,
	}, emit)
}

func (st *fileState) recordDegraded(sessionID string) {
	if sess, ok := st.run.sessions[sessionID]; ok && sess != nil {
		sess.degradedRecords++
		return
	}
	if st.curSession != nil {
		st.curSession.degradedRecords++
	}
}

func (st *fileState) switchSessionIfNeeded(nextSID, nextParent, nextSubID string, emit func(convert.Record) error) error {
	if nextSID == "" {
		return nil
	}
	if !st.hasSessionFromEvent {
		st.hasSessionFromEvent = true
		if st.curSession.stepsEmitted == 0 && st.curSession.usageEmitted == 0 && len(st.openTurns) == 0 && len(st.usageFIFO) == 0 {
			// Fold any pre-event counters (lines_read, early parse_error) from
			// the pending filename-derived bucket into the run-wide session.
			pending := st.curSession
			target := st.run.ensureSession(nextSID, st.relPath, st.isSubagent, nextParent, nextSubID)
			mergeSessionCounters(target, pending)
			st.curSession = target
			st.sessionID = nextSID
			st.parentSessionID = nextParent
			st.subagentID = nextSubID
			return nil
		}
		// Steps/usage were already emitted under the filename-derived default;
		// register it in runState before switching.
		defaultTarget := st.run.ensureSession(st.sessionID, st.relPath, st.isSubagent, st.parentSessionID, st.subagentID)
		mergeSessionCounters(defaultTarget, st.curSession)
		st.curSession = defaultTarget
	}

	if nextSID == st.sessionID {
		return nil
	}

	// Mid-file sessionId switch: flush open turns and drain usage under the
	// previous session before switching so turns are never misattributed.
	if err := st.flushAllTurns(emit); err != nil {
		return err
	}
	if err := st.drainUsageFIFO(emit); err != nil {
		return err
	}

	st.sessionID = nextSID
	st.parentSessionID = nextParent
	st.subagentID = nextSubID
	st.curSession = st.run.ensureSession(nextSID, st.relPath, st.isSubagent, nextParent, nextSubID)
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
	st.curSession.stepsEmitted++
	return st.run.stepIDBySession[st.sessionID]
}

func (st *fileState) recordParseError(msg string) {
	st.curSession.parseErrors++
	if st.curSession.firstParseError == "" {
		st.curSession.firstParseError = msg
	}
}

func (st *fileState) processEvent(ev *rawEvent, emit func(convert.Record) error) error {
	// Normalize and cap free-form identifiers at ingestion so no downstream
	// key, extra field, or envelope can grow unbounded.
	ev.UUID = capIdentifier(ev.UUID, maxIdentifierBytes)
	ev.SessionID = capIdentifier(ev.SessionID, maxIdentifierBytes)
	ev.AgentID = capIdentifier(ev.AgentID, maxIdentifierBytes)
	ev.Version = capIdentifier(ev.Version, maxIdentifierBytes)
	ev.RequestID = capIdentifier(ev.RequestID, maxIdentifierBytes)
	ev.Speed = capIdentifier(ev.Speed, maxIdentifierBytes)
	ev.CWD = capIdentifier(ev.CWD, maxCWDBytes)
	if ev.Message != nil {
		ev.Message.ID = capIdentifier(ev.Message.ID, maxIdentifierBytes)
		if ev.Message.Model != syntheticModel {
			ev.Message.Model = capIdentifier(ev.Message.Model, maxIdentifierBytes)
		}
		ev.Message.RequestID = capIdentifier(ev.Message.RequestID, maxIdentifierBytes)
		ev.Message.Speed = capIdentifier(ev.Message.Speed, maxIdentifierBytes)
		ev.Message.StopReason = capIdentifier(ev.Message.StopReason, maxIdentifierBytes)
		ev.Message.StopSequence = capIdentifier(ev.Message.StopSequence, maxIdentifierBytes)
		if ev.Message.Usage != nil {
			ev.Message.Usage.Speed = capIdentifier(ev.Message.Usage.Speed, maxIdentifierBytes)
			ev.Message.Usage.ServiceTier = capIdentifier(ev.Message.Usage.ServiceTier, maxIdentifierBytes)
			for i := range ev.Message.Usage.Iterations {
				it := &ev.Message.Usage.Iterations[i]
				if it.Model != syntheticModel {
					it.Model = capIdentifier(it.Model, maxIdentifierBytes)
				}
				it.Speed = capIdentifier(it.Speed, maxIdentifierBytes)
				it.ServiceTier = capIdentifier(it.ServiceTier, maxIdentifierBytes)
			}
		}
	}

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
		st.curSession.skippedSidechain++
		return nil
	}

	// Adopt or switch session identity. On a mid-file sessionId change, flush
	// open turns under the old session before switching so turns are never
	// misattributed and every session seen gets a session_meta.
	if ev.SessionID != "" || (ev.AgentID != "" && st.isSubagent) {
		nextParent := st.parentSessionID
		nextSub := st.subagentID
		if ev.SessionID != "" {
			if st.isSubagent {
				nextParent = ev.SessionID
			} else {
				nextParent = ev.SessionID
			}
		}
		if ev.AgentID != "" && st.isSubagent {
			nextSub = ev.AgentID
		}
		nextSID := nextParent
		if st.isSubagent {
			nextSID = fmt.Sprintf("%s:subagent:%s", nextParent, nextSub)
		}
		if err := st.switchSessionIfNeeded(nextSID, nextParent, nextSub, emit); err != nil {
			return err
		}
	}

	if ev.Version != "" {
		if st.curSession.agentVersion == "" {
			st.curSession.agentVersion = ev.Version
		}
		if st.run.firstTranscriptVersion == "" {
			st.run.firstTranscriptVersion = ev.Version
		}
	}

	// Handle summary / compaction boundary lines.
	if ev.Type == "summary" || (ev.Type == "system" && ev.Subtype == "compact_boundary") {
		st.curSession.compactionEvents++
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
		st.curSession.apiErrorEvents++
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
			st.curSession.apiErrorEvents++
			return st.recordAPIErrorUsage(ev, emit)
		}
		st.curSession.droppedSynthetic++
		return nil
	}
	if isAPIError {
		st.curSession.apiErrorEvents++
	}
	if msg.Model != "" && st.curSession.defaultModel == "" {
		st.curSession.defaultModel = msg.Model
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
			modelName = st.curSession.defaultModel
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
		if turn.textBytes < maxFieldTextBytes {
			turn.textParts = append(turn.textParts, text)
			turn.textBytes += len(text) + 2
		} else {
			turn.truncated = true
		}
	}
	if reasoning != "" {
		if turn.reasonBytes < maxFieldTextBytes {
			turn.reasonPart = append(turn.reasonPart, reasoning)
			turn.reasonBytes += len(reasoning) + 2
		} else {
			turn.truncated = true
		}
	}
	if baseKey != "" && len(turn.usageBaseKeys) < maxRecentUsageKeys && !containsString(turn.usageBaseKeys, baseKey) {
		turn.usageBaseKeys = append(turn.usageBaseKeys, baseKey)
	}

	for _, tb := range toolBlocks {
		callID := capIdentifier(stringField(tb, "id"), maxIdentifierBytes)
		if callID == "" {
			callID = capIdentifier(stringField(tb, "tool_use_id"), maxIdentifierBytes)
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
		if len(turn.toolCalls) >= maxToolCallsPerTurn {
			turn.truncatedToolCalls++
			turn.truncated = true
			st.completedCalls.Add(callID)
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
				FunctionName: capIdentifier(stringField(tb, "name"), maxIdentifierBytes),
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
				callID := capIdentifier(stringField(m, "tool_use_id"), maxIdentifierBytes)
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
					if isErr, ok := m["is_error"].(bool); ok {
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
	if turn.truncatedToolCalls > 0 {
		extra = ensureExtraMap(extra)
		extra["truncated_tool_calls"] = turn.truncatedToolCalls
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

// emitBoundedStep routes every ATIF step through the single emitRecord choke
// point, which enforces full-envelope size <= MaxNormalizerLineBytes, L1 +
// ATIF-v1.8 schema validity, and lossless-metrics degradation on overflow.
func (st *fileState) emitBoundedStep(step *atifv18.Step, emit func(convert.Record) error) error {
	return st.emitRecord(convert.Record{
		Type:      convert.RecordTypeATIFStep,
		SessionID: st.sessionID,
		ATIFStep:  step,
	}, emit)
}

func (st *fileState) recordAssistantUsage(ev *rawEvent, isAPIError bool, emit func(convert.Record) error) (string, error) {
	msg := ev.Message
	rawReqID := firstNonEmpty(ev.RequestID, msg.RequestID)
	shapedReqID := shapeGateRequestID(rawReqID)
	eventTS := normalizeTimestampStrict(ev.Timestamp)
	if eventTS == "" {
		// Never fabricate 1970-01-01T00:00:00Z; mark as parse error and
		// skip emitting a usage_record with a synthetic timestamp.
		if msg.Usage != nil || isAPIError {
			st.recordParseError(fmt.Sprintf("line %d: missing or invalid timestamp %q on assistant usage event", st.curSession.linesRead, ev.Timestamp))
		}
		return "", nil
	}
	baseKey := st.buildDedupeKey(msg.ID, rawReqID, st.sessionID, ev.UUID)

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
		st.recordParseError(fmt.Sprintf("line %d: missing or invalid timestamp %q on api_error event", st.curSession.linesRead, ev.Timestamp))
		return nil
	}
	baseKey := st.buildDedupeKey(msgID, rawReqID, st.sessionID, ev.UUID)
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
	recs := entry.records()
	if len(recs) == 0 {
		return nil
	}

	// Enforce run-wide base-key supersession: once a base key has emitted in
	// either aggregate or iterations form (across files, generations, or
	// post-eviction windows), suppress subsequent emissions for the same base
	// key so per-rid1 totals are never double-counted.
	bkh := hashKey16(entry.baseKey)
	if st.run.baseKeyFlags[bkh]&baseKeyUsageEmitted != 0 {
		for _, rec := range recs {
			if sess, ok := st.run.sessions[rec.SessionID]; ok && sess != nil {
				sess.duplicateUsageSkipped++
			} else {
				st.curSession.duplicateUsageSkipped++
			}
		}
		return nil
	}
	st.run.baseKeyFlags[bkh] |= baseKeyUsageEmitted

	for _, rec := range recs {
		// Guarantee run-wide dedupe_key uniqueness across all files,
		// generations, and post-eviction late chunks.
		kh := hashKey16(rec.DedupeKey)
		if _, seen := st.run.emittedDedupeKeys[kh]; seen {
			if sess, ok := st.run.sessions[rec.SessionID]; ok && sess != nil {
				sess.duplicateUsageSkipped++
			} else {
				st.curSession.duplicateUsageSkipped++
			}
			continue
		}
		st.run.emittedDedupeKeys[kh] = struct{}{}

		recCopy := rec
		if sess, ok := st.run.sessions[rec.SessionID]; ok && sess != nil {
			sess.usageEmitted++
		} else {
			st.curSession.usageEmitted++
		}
		if err := st.emitRecord(convert.Record{
			Type:  convert.RecordTypeUsage,
			Usage: &recCopy,
		}, emit); err != nil {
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

func (st *fileState) effectiveForceUnverified() bool {
	if st.run.explicitHarnessVersion != "" {
		return st.run.explicitForceUnverif
	}
	ver := st.curSession.agentVersion
	if ver == "" {
		ver = st.run.firstTranscriptVersion
	}
	return !IsTestedHarnessVersion(ver)
}

func (st *fileState) effectiveTokenStatus(base string) string {
	if st.effectiveForceUnverified() {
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
		if st.run.baseKeyFlags[bh]&baseKeyATIFEmitted != 0 {
			continue
		}
		entry, ok := st.usageByKey[bk]
		if !ok {
			continue
		}
		st.run.baseKeyFlags[bh] |= baseKeyATIFEmitted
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
	if len(raw) <= maxIdentifierBytes && anthropicRequestIDPattern.MatchString(raw) {
		return raw
	}
	return ""
}

// buildDedupeKey constructs an injective, deterministic dedupe key whose
// components are %-escaped so raw ':' or ':iter:N' substrings cannot collide
// across fields or with iteration suffixes. Events without any ID receive a
// deterministic per-file ordinal so N id-less API errors remain N distinct rows.
func (st *fileState) buildDedupeKey(msgID, reqID, sessionID, uuid string) string {
	if msgID != "" || reqID != "" {
		return fmt.Sprintf("claude:%s:%s", escapeDedupePart(msgID), escapeDedupePart(reqID))
	}
	if uuid != "" {
		return fmt.Sprintf("claude:u:%s:%s", escapeDedupePart(sessionID), escapeDedupePart(uuid))
	}
	st.idlessErrorOrdinal++
	return fmt.Sprintf("claude:e:%s:%s:%d", escapeDedupePart(sessionID), st.fileTag, st.idlessErrorOrdinal)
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
		mediaType = capIdentifier(stringField(src, "media_type"), maxIdentifierBytes)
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

func formatToolResult(block map[string]any, toolUseResultRaw json.RawMessage) (string, bool) {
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
	if len(parts) == 0 && len(toolUseResultRaw) > 0 {
		var toolUseResult map[string]any
		if decodeJSONObjectIfObject(toolUseResultRaw, &toolUseResult) && len(toolUseResult) > 0 {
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
