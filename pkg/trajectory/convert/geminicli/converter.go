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

// Package geminicli implements the whole-run, streaming, deterministic Track 2
// L1 Go converter for Gemini CLI native append-only JSONL session transcripts
// (.gemini/tmp/<workspace>/chats/session-*.jsonl, Gemini CLI v0.40+).
//
// Built on pkg/trajectory/convert/kit so all Track 2 L1 output invariants
// (<= 1 MiB lines, L1 + ATIF-v1.8 schema validity, run-wide dedupe_key
// uniqueness, single session_meta per session, 256-byte session_id cap,
// 10,000 sessions/run cap, strict timestamps, O(requests) memory) hold by
// construction.
package geminicli

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// HarnessName is the canonical harness identifier for Gemini CLI.
	HarnessName = "gemini-cli"
	// ParserVersion is the Track 2 L1 parser version emitted by this converter.
	ParserVersion = "gemini-cli-1"
	// AgentName is the ATIF agent.name emitted in session_meta.
	AgentName = "gemini-cli"

	// maxInputLineBytes caps a single raw JSONL line read from disk so a
	// hostile multi-hundred-MiB line without newlines cannot exhaust memory.
	maxInputLineBytes = 16 * 1024 * 1024

	// Bounded replay window limits: keeps normal sessions 100% in-window for
	// exact $rewindTo / message_update / upsert-by-id replay while guaranteeing
	// O(1) window memory on 200 MiB+ / 2 GiB streams.
	maxBufferedMessages = 256
	maxBufferedBytes    = 2 * 1024 * 1024

	// Per-message ingestion bounds to keep window and pending-update entries compact.
	maxPendingUpdates       = 256
	maxPendingUpdateBytes   = 2 * 1024 * 1024
	maxMessageTextBytes     = 256 * 1024
	maxThoughtsPerMessage   = 64
	maxThoughtTextBytes     = 32 * 1024
	maxToolCallsPerMessage  = 64
	maxToolArgsBytes        = 64 * 1024
	maxToolArgsPreviewBytes = 4 * 1024
	maxToolResultBytes      = 128 * 1024
	maxRewoundIDTrack       = 1024
	maxRewoundCopiesPerID   = 32
	maxEmittedStepIDTrack   = 4096
)

// testedGeminiCLIVersionPatterns lists the Gemini CLI version globs validated
// against this parser version: v0.40+ JSONL format through verified 0.71.x
// (0.62.0 Track 1 OTLP fixture, 0.68.0 hook fixture, 0.71.1 live JSONL capture).
// Pre-JSONL versions (e.g. 0.4.x, 0.39.x) and untested future releases (0.72+,
// 1.x) still convert, but usage records degrade to token_status=unverified.
var testedGeminiCLIVersionPatterns = []string{"0.4[0-9].*", "0.5[0-9].*", "0.6[0-9].*", "0.7[01].*"}

var defaultSessionStatKeys = []string{
	"lines_read",
	"partial_trailing_lines",
	"rewound_messages",
	"rewound_copies_evicted",
	"pending_updates_dropped",
	"truncated_tool_args",
}

func init() {
	convert.Register(New())
}

// Converter implements convert.Converter for Gemini CLI JSONL session files.
type Converter struct{}

// New returns a stateless Gemini CLI trajectory converter.
func New() *Converter { return &Converter{} }

// Harness returns "gemini-cli".
func (*Converter) Harness() string { return HarnessName }

// ParserVersion returns "gemini-cli-1".
func (*Converter) ParserVersion() string { return ParserVersion }

// ATIFSchemaVersion implements convert.Converter.
func (*Converter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

// rawLine is the type-tolerant envelope for any JSONL line in a Gemini CLI
// session file: header, $set mutation, $rewindTo mutation, message_update, or
// user/gemini/info/error/warning message record.
type rawLine struct {
	// Session header fields (line 1)
	SessionID       kit.FlexString `json:"sessionId"`
	ProjectHash     kit.FlexString `json:"projectHash"`
	StartTime       kit.FlexString `json:"startTime"`
	LastUpdated     kit.FlexString `json:"lastUpdated"`
	Kind            kit.FlexString `json:"kind"`
	IsSubagent      kit.FlexBool   `json:"isSubagent"`
	ParentSessionID kit.FlexString `json:"parentSessionId"`
	SubagentID      kit.FlexString `json:"subagentId"`
	Version         kit.FlexString `json:"version"`
	CLIVersion      kit.FlexString `json:"cliVersion"`

	// Event-sourced mutations
	Set      json.RawMessage `json:"$set"`
	RewindTo kit.FlexString  `json:"$rewindTo"`

	// Message fields
	ID        kit.FlexString  `json:"id"`
	Type      kit.FlexString  `json:"type"`
	Timestamp kit.FlexString  `json:"timestamp"`
	Model     kit.FlexString  `json:"model"`
	Content   json.RawMessage `json:"content"`
	Thoughts  json.RawMessage `json:"thoughts"`
	ToolCalls json.RawMessage `json:"toolCalls"`
	Tokens    json.RawMessage `json:"tokens"`
}

type rawSetPayload struct {
	SessionID       kit.FlexString `json:"sessionId"`
	Kind            kit.FlexString `json:"kind"`
	IsSubagent      kit.FlexBool   `json:"isSubagent"`
	ParentSessionID kit.FlexString `json:"parentSessionId"`
	SubagentID      kit.FlexString `json:"subagentId"`
	Model           kit.FlexString `json:"model"`
	Version         kit.FlexString `json:"version"`
	CLIVersion      kit.FlexString `json:"cliVersion"`
	LastUpdated     kit.FlexString `json:"lastUpdated"`
}

type rawTokens struct {
	Input    kit.FlexInt64Ptr `json:"input"`
	Output   kit.FlexInt64Ptr `json:"output"`
	Cached   kit.FlexInt64Ptr `json:"cached"`
	Thoughts kit.FlexInt64Ptr `json:"thoughts"`
	Tool     kit.FlexInt64Ptr `json:"tool"`
	Total    kit.FlexInt64Ptr `json:"total"`
}

type rawThought struct {
	Subject     kit.FlexString `json:"subject"`
	Description kit.FlexString `json:"description"`
	Timestamp   kit.FlexString `json:"timestamp"`
}

type rawToolCall struct {
	ID            kit.FlexString  `json:"id"`
	Name          kit.FlexString  `json:"name"`
	Args          json.RawMessage `json:"args"`
	Result        json.RawMessage `json:"result"`
	ResultDisplay json.RawMessage `json:"resultDisplay"`
	Status        kit.FlexString  `json:"status"`
	Timestamp     kit.FlexString  `json:"timestamp"`
}

type geminiTokens struct {
	Input    *int64
	Output   *int64
	Cached   *int64
	Thoughts *int64
	Tool     *int64
	Total    *int64
}

func (t *geminiTokens) mergeFrom(src *geminiTokens) {
	if src == nil {
		return
	}
	if src.Input != nil {
		v := *src.Input
		t.Input = &v
	}
	if src.Output != nil {
		v := *src.Output
		t.Output = &v
	}
	if src.Cached != nil {
		v := *src.Cached
		t.Cached = &v
	}
	if src.Thoughts != nil {
		v := *src.Thoughts
		t.Thoughts = &v
	}
	if src.Tool != nil {
		v := *src.Tool
		t.Tool = &v
	}
	if src.Total != nil {
		v := *src.Total
		t.Total = &v
	}
}

type geminiToolCall struct {
	ID        string
	Name      string
	Args      map[string]any
	Result    string
	HasRes    bool
	Status    string
	Timestamp string
	ApproxB   int
}

type geminiMessage struct {
	ID                  string
	Type                string
	Timestamp           string
	Model               string
	Text                string
	HasFuncResponseOnly bool
	Reasoning           string
	ToolCalls           []geminiToolCall
	Tokens              *geminiTokens
	FileOrdinal         int
	RewindGen           int
	ApproxBytes         int
}

func (m *geminiMessage) recomputeApproxBytes() int {
	n := len(m.ID) + len(m.Type) + len(m.Timestamp) + len(m.Model) + len(m.Text) + len(m.Reasoning) + 128
	for _, tc := range m.ToolCalls {
		n += tc.ApproxB
	}
	m.ApproxBytes = n
	return n
}

type tokenFingerprint struct {
	HasTokens bool
	Input     int64
	Output    int64
	Cached    int64
	Thoughts  int64
	Tool      int64
}

func makeTokenFingerprint(t *geminiTokens) tokenFingerprint {
	if t == nil {
		return tokenFingerprint{}
	}
	return tokenFingerprint{
		HasTokens: true,
		Input:     kit.PtrVal(t.Input),
		Output:    kit.PtrVal(t.Output),
		Cached:    kit.PtrVal(t.Cached),
		Thoughts:  kit.PtrVal(t.Thoughts),
		Tool:      kit.PtrVal(t.Tool),
	}
}

type rewoundCopy struct {
	ts        string
	tok       tokenFingerprint
	rewindGen int
}

type rewoundRecord struct {
	count  int
	copies []rewoundCopy
}

func (r *rewoundRecord) findCopy(ts string, tok tokenFingerprint) (int, bool) {
	for _, c := range r.copies {
		if c.ts == ts && c.tok == tok {
			return c.rewindGen, true
		}
	}
	return 0, false
}

type pendingUpdate struct {
	id          string
	elem        *list.Element
	Type        string
	Timestamp   string
	Model       string
	HasContent  bool
	Text        string
	HasFuncOnly bool
	HasThoughts bool
	Reasoning   string
	HasTools    bool
	ToolCalls   []geminiToolCall
	Tokens      *geminiTokens
	ApproxBytes int
}

func (u *pendingUpdate) recomputeApproxBytes() int {
	n := len(u.id) + len(u.Type) + len(u.Timestamp) + len(u.Model) + len(u.Text) + len(u.Reasoning) + 128
	for _, tc := range u.ToolCalls {
		n += tc.ApproxB
	}
	u.ApproxBytes = n
	return n
}

type fileState struct {
	relPath    string
	pathHash   string
	generation int
	em         *kit.Emitter
	emV2       *kit.EmitterV2
	harnessVer string

	// Bound session (nil until first header/flush/EOF).
	sess            *kit.Session
	headerSessionID string
	isSubagent      bool
	parentSessionID string
	subagentID      string
	agentVersion    string
	defaultModel    string

	// Pre-bind counters folded into sess once bound.
	pendingLinesRead      int
	pendingPartialLines   int
	pendingParseErrors    int
	firstPendingParseErr  string
	pendingUpdatesDropped int
	pendingTruncToolArgs  int

	// Bounded replay window.
	window        []*geminiMessage
	bufferedBytes int
	nextOrdinal   int

	// Bounded out-of-order message_update buffer (capped by both entry count
	// and byte budget; container/list gives O(1) remove on consume and O(1)
	// oldest-entry eviction with zero stale entries).
	pendingUpd      map[string]*pendingUpdate
	pendingUpdList  *list.List
	pendingUpdBytes int

	// Bounded rewound-ID occurrence tracker for injective post-rewind ID reuse
	// and deduplication of late upserts of rewound messages.
	rewoundInfo  map[string]rewoundRecord
	rewoundOrder []string

	// Per-session emitted ATIF step ID tracker shared across files/generations.
	emittedSteps map[string]*kit.BoundedSet
}

// Convert converts all Gemini CLI session JSONL files in a run into canonical
// Track 2 L1 records (usage_record, atif_step, session_meta).
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return errors.New("geminicli.Convert: nil emit callback")
	}
	harnessVer := kit.CapIdentifier(strings.TrimSpace(in.HarnessVersion), kit.DefaultMaxIdentifierBytes)
	em, err := kit.NewEmitter(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersion,
		AgentName:     AgentName,
		Sessions:      kit.NewSessionTracker(0, harnessVer),
	}, emit)
	if err != nil {
		return err
	}

	emittedSteps := make(map[string]*kit.BoundedSet)
	files := kit.SortFiles(in.Files)

	for _, file := range files {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if file.Reader == nil {
			continue
		}
		if err := c.convertFile(ctx, em, nil, file, harnessVer, emittedSteps); err != nil {
			return err
		}
	}

	fallbackVer := harnessVer
	if fallbackVer == "" {
		fallbackVer = "unknown"
	}
	return em.EmitAllSessionMeta(fallbackVer, defaultSessionStatKeys)
}

func (c *Converter) convertFile(
	ctx context.Context,
	em *kit.Emitter,
	emV2 *kit.EmitterV2,
	file convert.File,
	harnessVer string,
	emittedSteps map[string]*kit.BoundedSet,
) error {
	fs := &fileState{
		relPath:        file.NativeRelativePath,
		pathHash:       kit.SHA256Hex16(file.NativeRelativePath),
		generation:     file.Generation,
		em:             em,
		emV2:           emV2,
		harnessVer:     harnessVer,
		agentVersion:   harnessVer,
		pendingUpd:     make(map[string]*pendingUpdate),
		pendingUpdList: list.New(),
		rewoundInfo:    make(map[string]rewoundRecord),
		emittedSteps:   emittedSteps,
	}

	br := bufio.NewReaderSize(file.Reader, 64*1024)
	lineNo := 0
	for {
		if ctx != nil && lineNo%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		raw, hasNewline, tooLong, err := readLineCapped(br, maxInputLineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read %s: %w", file.NativeRelativePath, err)
		}
		eof := errors.Is(err, io.EOF)
		if len(raw) == 0 && !tooLong {
			if eof {
				break
			}
			continue
		}
		lineNo++
		fs.addLinesRead(1)

		if tooLong {
			fs.recordParseError(fmt.Sprintf("line %d exceeds max size %d bytes", lineNo, maxInputLineBytes))
			if eof {
				break
			}
			continue
		}

		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			if eof {
				break
			}
			continue
		}

		if err := fs.processLine(trimmed, lineNo, !hasNewline && eof); err != nil {
			return err
		}
		if eof {
			break
		}
	}

	// Flush all remaining buffered messages in order.
	if err := fs.flushAll(); err != nil {
		return err
	}

	// If the file had parse errors or header metadata but never bound a session
	// yet, ensure the session so stats.parse_error and session_meta are emitted.
	if fs.sess == nil && (fs.headerSessionID != "" || fs.pendingParseErrors > 0 || fs.pendingLinesRead > 0) {
		fs.ensureSession()
	}
	return nil
}

func (fs *fileState) addLinesRead(n int) {
	if fs.sess != nil {
		fs.sess.AddStat("lines_read", n)
	} else {
		fs.pendingLinesRead += n
	}
}

func (fs *fileState) addPartialTrailingLine() {
	if fs.sess != nil {
		fs.sess.AddStat("partial_trailing_lines", 1)
	} else {
		fs.pendingPartialLines++
	}
}

func (fs *fileState) addPendingUpdatesDropped(n int) {
	if n <= 0 {
		return
	}
	if fs.sess != nil {
		fs.sess.AddStat("pending_updates_dropped", n)
	} else {
		fs.pendingUpdatesDropped += n
	}
}

func (fs *fileState) addTruncatedToolArgs(n int) {
	if n <= 0 {
		return
	}
	if fs.sess != nil {
		fs.sess.AddStat("truncated_tool_args", n)
	} else {
		fs.pendingTruncToolArgs += n
	}
}

func (fs *fileState) recordParseError(msg string) {
	if fs.sess != nil {
		fs.sess.RecordParseError(msg)
		return
	}
	fs.pendingParseErrors++
	if fs.firstPendingParseErr == "" {
		fs.firstPendingParseErr = msg
	}
}

func (fs *fileState) ensureSession() *kit.Session {
	if fs.sess != nil {
		return fs.sess
	}
	rawSID := fs.headerSessionID
	if rawSID == "" {
		rawSID = fallbackSessionIDFromPath(fs.relPath)
	}
	parentSID := ""
	if fs.isSubagent && fs.parentSessionID != "" {
		parentSID = kit.CapSessionID(fs.parentSessionID)
	}
	subID := fs.subagentID
	if fs.isSubagent && subID == "" {
		subID = kit.CapSessionID(rawSID)
	}
	sess := fs.sessions().Ensure(rawSID, fs.relPath, fs.isSubagent, parentSID, subID)
	if fs.agentVersion != "" && sess.AgentVersion == "" {
		sess.AgentVersion = fs.agentVersion
	}
	if fs.defaultModel != "" && sess.DefaultModel == "" {
		sess.DefaultModel = fs.defaultModel
	}
	if fs.pendingLinesRead > 0 {
		sess.AddStat("lines_read", fs.pendingLinesRead)
		fs.pendingLinesRead = 0
	}
	if fs.pendingPartialLines > 0 {
		sess.AddStat("partial_trailing_lines", fs.pendingPartialLines)
		fs.pendingPartialLines = 0
	}
	if fs.pendingUpdatesDropped > 0 {
		sess.AddStat("pending_updates_dropped", fs.pendingUpdatesDropped)
		fs.pendingUpdatesDropped = 0
	}
	if fs.pendingTruncToolArgs > 0 {
		sess.AddStat("truncated_tool_args", fs.pendingTruncToolArgs)
		fs.pendingTruncToolArgs = 0
	}
	if fs.pendingParseErrors > 0 {
		for i := 0; i < fs.pendingParseErrors; i++ {
			if i == 0 {
				sess.RecordParseError(fs.firstPendingParseErr)
			} else {
				sess.RecordParseError("")
			}
		}
		fs.pendingParseErrors = 0
		fs.firstPendingParseErr = ""
	}
	fs.sess = sess
	return sess
}

func (fs *fileState) effectiveVersion() string {
	if fs.agentVersion != "" {
		return fs.agentVersion
	}
	if fs.sess != nil && fs.sess.AgentVersion != "" {
		return fs.sess.AgentVersion
	}
	return fs.harnessVer
}

func (fs *fileState) processLine(trimmed []byte, lineNo int, trailingPartial bool) error {
	if trimmed[0] != '{' {
		if trailingPartial {
			fs.addPartialTrailingLine()
		}
		fs.recordParseError(fmt.Sprintf("line %d: expected JSON object", lineNo))
		return nil
	}

	var rl rawLine
	if err := json.Unmarshal(trimmed, &rl); err != nil {
		if trailingPartial {
			fs.addPartialTrailingLine()
		}
		fs.recordParseError(fmt.Sprintf("line %d: invalid JSON: %v", lineNo, err))
		return nil
	}

	// 1. $set metadata update
	if len(bytes.TrimSpace(rl.Set)) > 0 {
		var setPayload rawSetPayload
		if kit.DecodeJSONObjectIfObject(rl.Set, &setPayload) {
			if err := fs.applyMetadata(
				string(setPayload.SessionID),
				string(setPayload.Kind),
				bool(setPayload.IsSubagent),
				string(setPayload.ParentSessionID),
				string(setPayload.SubagentID),
				string(setPayload.Model),
				kit.FirstNonEmpty(string(setPayload.CLIVersion), string(setPayload.Version)),
			); err != nil {
				return err
			}
		}
		return nil
	}

	// 2. $rewindTo mutation
	if hasRewindToKey(trimmed) {
		targetID := kit.CapIdentifier(strings.TrimSpace(string(rl.RewindTo)), kit.DefaultMaxIdentifierBytes)
		return fs.applyRewind(targetID)
	}

	lineType := strings.TrimSpace(string(rl.Type))

	// 3. message_update mutation
	if lineType == "message_update" {
		id := kit.CapIdentifier(strings.TrimSpace(string(rl.ID)), kit.DefaultMaxIdentifierBytes)
		if id == "" {
			return nil
		}
		fs.applyMessageUpdate(id, &rl)
		return nil
	}

	// 4. Session header line (has sessionId and no message type)
	if lineType == "" && strings.TrimSpace(string(rl.SessionID)) != "" {
		if err := fs.applyMetadata(
			string(rl.SessionID),
			string(rl.Kind),
			bool(rl.IsSubagent),
			string(rl.ParentSessionID),
			string(rl.SubagentID),
			string(rl.Model),
			kit.FirstNonEmpty(string(rl.CLIVersion), string(rl.Version)),
		); err != nil {
			return err
		}
		fs.ensureSession()
		return nil
	}

	// 5. Message record
	if lineType == "" {
		// Unrecognized metadata/control object without type or sessionId; ignore cleanly.
		return nil
	}

	return fs.ingestMessage(lineType, &rl)
}

func (fs *fileState) applyMetadata(sid, kind string, isSub bool, parentSID, subID, model, ver string) error {
	sid = strings.TrimSpace(sid)
	kind = strings.ToLower(strings.TrimSpace(kind))
	parentSID = strings.TrimSpace(parentSID)
	subID = kit.CapIdentifier(strings.TrimSpace(subID), kit.DefaultMaxIdentifierBytes)
	model = kit.CapIdentifier(strings.TrimSpace(model), kit.DefaultMaxIdentifierBytes)
	ver = kit.CapIdentifier(strings.TrimSpace(ver), kit.DefaultMaxIdentifierBytes)

	if kind == "subagent" || isSub || parentSID != "" {
		fs.isSubagent = true
	}
	if parentSID != "" {
		fs.parentSessionID = parentSID
	}
	if subID != "" {
		fs.subagentID = subID
	}
	if ver != "" && fs.agentVersion == "" {
		fs.agentVersion = ver
	}
	if model != "" && fs.defaultModel == "" {
		fs.defaultModel = model
	}

	if sid != "" {
		fs.headerSessionID = sid
		if fs.sess != nil {
			// Update metadata on existing session if same ID, or switch if sessionId changed.
			if fs.sess.SessionID != kit.CapSessionID(sid) {
				// Flush any pending messages belonging to the previous session before switching.
				if err := fs.flushAll(); err != nil {
					return err
				}
				fs.sess = nil
				fs.ensureSession()
			}
		}
	}

	if fs.sess != nil {
		if fs.agentVersion != "" && fs.sess.AgentVersion == "" {
			fs.sess.AgentVersion = fs.agentVersion
		}
		if fs.defaultModel != "" && fs.sess.DefaultModel == "" {
			fs.sess.DefaultModel = fs.defaultModel
		}
		if fs.isSubagent && !fs.sess.IsSubagent {
			fs.sess.IsSubagent = true
			if fs.parentSessionID != "" {
				fs.sess.ParentSessionID = kit.CapSessionID(fs.parentSessionID)
			}
			if fs.subagentID != "" {
				fs.sess.SubagentID = fs.subagentID
			} else if fs.sess.SubagentID == "" {
				fs.sess.SubagentID = fs.sess.SessionID
			}
		}
	}
	return nil
}

func (fs *fileState) ingestMessage(lineType string, rl *rawLine) error {
	fs.nextOrdinal++
	id := kit.CapIdentifier(strings.TrimSpace(string(rl.ID)), kit.DefaultMaxIdentifierBytes)
	ts := kit.NormalizeTimestampStrict(string(rl.Timestamp))
	model := kit.CapIdentifier(strings.TrimSpace(string(rl.Model)), kit.DefaultMaxIdentifierBytes)
	if model != "" && fs.defaultModel == "" {
		fs.defaultModel = model
		if fs.sess != nil && fs.sess.DefaultModel == "" {
			fs.sess.DefaultModel = model
		}
	}

	text, hasFuncOnly := extractContent(rl.Content)
	reasoning := extractThoughts(rl.Thoughts)
	toolCalls, truncArgs := extractToolCalls(rl.ToolCalls)
	fs.addTruncatedToolArgs(truncArgs)
	tokens := extractTokens(rl.Tokens)

	// Check if a message with this ID is already in the active window (0.71.1
	// append-only in-place upsert when toolCalls and results arrive).
	if id != "" {
		for _, existing := range fs.window {
			if existing.ID == id {
				oldB := existing.ApproxBytes
				existing.Type = lineType
				if ts != "" {
					existing.Timestamp = ts
				}
				if model != "" {
					existing.Model = model
				}
				if len(bytes.TrimSpace(rl.Content)) > 0 {
					existing.Text = text
					existing.HasFuncResponseOnly = hasFuncOnly
				}
				if len(bytes.TrimSpace(rl.Thoughts)) > 0 {
					existing.Reasoning = reasoning
				}
				if len(bytes.TrimSpace(rl.ToolCalls)) > 0 {
					existing.ToolCalls = toolCalls
				}
				if tokens != nil {
					if existing.Tokens == nil {
						existing.Tokens = tokens
					} else {
						existing.Tokens.mergeFrom(tokens)
					}
				}
				newB := existing.recomputeApproxBytes()
				fs.bufferedBytes += newB - oldB
				return fs.evictIfOverBudget()
			}
		}
	}

	msg := &geminiMessage{
		ID:                  id,
		Type:                lineType,
		Timestamp:           ts,
		Model:               model,
		Text:                text,
		HasFuncResponseOnly: hasFuncOnly,
		Reasoning:           reasoning,
		ToolCalls:           toolCalls,
		Tokens:              tokens,
		FileOrdinal:         fs.nextOrdinal,
	}
	if id != "" {
		if upd, ok := fs.pendingUpd[id]; ok {
			applyPendingUpdateToMessage(msg, upd)
			fs.removePendingUpdate(upd)
		}
		if rec, ok := fs.rewoundInfo[id]; ok && rec.count > 0 {
			// If a post-rewind line arrives for an already-rewound message ID
			// with a timestamp and token breakdown matching any tracked rewound
			// copy for this ID, restore that copy's RewindGen so the kit's
			// DedupeGuard deduplicates it rather than double-counting. A
			// genuinely new post-rewind call reusing the ID gets an injective
			// :rw<N> dedupe suffix.
			if matchedGen, matched := rec.findCopy(msg.Timestamp, makeTokenFingerprint(msg.Tokens)); matched {
				msg.RewindGen = matchedGen
			} else {
				msg.RewindGen = rec.count
			}
		}
	}
	msg.recomputeApproxBytes()

	fs.window = append(fs.window, msg)
	fs.bufferedBytes += msg.ApproxBytes
	return fs.evictIfOverBudget()
}

func (fs *fileState) removePendingUpdate(upd *pendingUpdate) {
	if upd == nil {
		return
	}
	delete(fs.pendingUpd, upd.id)
	if upd.elem != nil {
		fs.pendingUpdList.Remove(upd.elem)
		upd.elem = nil
	}
	fs.pendingUpdBytes -= upd.ApproxBytes
	if fs.pendingUpdBytes < 0 {
		fs.pendingUpdBytes = 0
	}
}

func (fs *fileState) evictPendingUpdatesIfOverBudget() {
	for len(fs.pendingUpd) > maxPendingUpdates || (len(fs.pendingUpd) > 0 && fs.pendingUpdBytes > maxPendingUpdateBytes) {
		front := fs.pendingUpdList.Front()
		if front == nil {
			break
		}
		oldest, _ := front.Value.(*pendingUpdate)
		fs.removePendingUpdate(oldest)
		fs.addPendingUpdatesDropped(1)
	}
}

func (fs *fileState) applyMessageUpdate(id string, rl *rawLine) {
	upd := &pendingUpdate{
		id:        id,
		Type:      strings.TrimSpace(string(rl.Type)),
		Timestamp: kit.NormalizeTimestampStrict(string(rl.Timestamp)),
		Model:     kit.CapIdentifier(strings.TrimSpace(string(rl.Model)), kit.DefaultMaxIdentifierBytes),
		Tokens:    extractTokens(rl.Tokens),
	}
	if upd.Type == "message_update" {
		upd.Type = ""
	}
	if len(bytes.TrimSpace(rl.Content)) > 0 {
		upd.HasContent = true
		upd.Text, upd.HasFuncOnly = extractContent(rl.Content)
	}
	if len(bytes.TrimSpace(rl.Thoughts)) > 0 {
		upd.HasThoughts = true
		upd.Reasoning = extractThoughts(rl.Thoughts)
	}
	if len(bytes.TrimSpace(rl.ToolCalls)) > 0 {
		upd.HasTools = true
		var truncArgs int
		upd.ToolCalls, truncArgs = extractToolCalls(rl.ToolCalls)
		fs.addTruncatedToolArgs(truncArgs)
	}

	for _, existing := range fs.window {
		if existing.ID == id {
			oldB := existing.ApproxBytes
			applyPendingUpdateToMessage(existing, upd)
			newB := existing.recomputeApproxBytes()
			fs.bufferedBytes += newB - oldB
			return
		}
	}

	// Out-of-order update: buffer in entry- and byte-bounded LRU/FIFO map.
	// If a single update exceeds the byte budget on its own, degrade by
	// dropping bulky text/reasoning/tool payloads while keeping metadata/tokens.
	upd.recomputeApproxBytes()
	if upd.ApproxBytes > maxPendingUpdateBytes {
		upd.Text = ""
		upd.Reasoning = ""
		upd.ToolCalls = nil
		upd.HasContent = false
		upd.HasThoughts = false
		upd.HasTools = false
		upd.recomputeApproxBytes()
		fs.addPendingUpdatesDropped(1)
	}

	if prev, ok := fs.pendingUpd[id]; ok {
		oldB := prev.ApproxBytes
		mergePendingUpdate(prev, upd)
		newB := prev.recomputeApproxBytes()
		if newB > maxPendingUpdateBytes {
			prev.Text = ""
			prev.Reasoning = ""
			prev.ToolCalls = nil
			prev.HasContent = false
			prev.HasThoughts = false
			prev.HasTools = false
			newB = prev.recomputeApproxBytes()
			fs.addPendingUpdatesDropped(1)
		}
		fs.pendingUpdBytes += newB - oldB
		fs.evictPendingUpdatesIfOverBudget()
		return
	}

	upd.elem = fs.pendingUpdList.PushBack(upd)
	fs.pendingUpd[id] = upd
	fs.pendingUpdBytes += upd.ApproxBytes
	fs.evictPendingUpdatesIfOverBudget()
}

func applyPendingUpdateToMessage(msg *geminiMessage, upd *pendingUpdate) {
	if upd.Type != "" {
		msg.Type = upd.Type
	}
	if upd.Timestamp != "" {
		msg.Timestamp = upd.Timestamp
	}
	if upd.Model != "" {
		msg.Model = upd.Model
	}
	if upd.HasContent {
		msg.Text = upd.Text
		msg.HasFuncResponseOnly = upd.HasFuncOnly
	}
	if upd.HasThoughts {
		msg.Reasoning = upd.Reasoning
	}
	if upd.HasTools {
		msg.ToolCalls = upd.ToolCalls
	}
	if upd.Tokens != nil {
		if msg.Tokens == nil {
			msg.Tokens = &geminiTokens{}
		}
		msg.Tokens.mergeFrom(upd.Tokens)
	}
}

func mergePendingUpdate(dst, src *pendingUpdate) {
	if src.Type != "" {
		dst.Type = src.Type
	}
	if src.Timestamp != "" {
		dst.Timestamp = src.Timestamp
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.HasContent {
		dst.HasContent = true
		dst.Text = src.Text
		dst.HasFuncOnly = src.HasFuncOnly
	}
	if src.HasThoughts {
		dst.HasThoughts = true
		dst.Reasoning = src.Reasoning
	}
	if src.HasTools {
		dst.HasTools = true
		dst.ToolCalls = src.ToolCalls
	}
	if src.Tokens != nil {
		if dst.Tokens == nil {
			dst.Tokens = &geminiTokens{}
		}
		dst.Tokens.mergeFrom(src.Tokens)
	}
}

// applyRewind handles {"$rewindTo": "<targetID>"}:
//   - Truncates the active message window from targetID onward (or clears all
//     if targetID is not found in the active window).
//   - Emits usage_records for any rewound gemini messages (API spend happened,
//     matching Track 1) with injective dedupe keys.
//   - Suppresses ATIF steps for rewound messages so ATIF reflects the replayed
//     final state.
func (fs *fileState) applyRewind(targetID string) error {
	idx := -1
	if targetID != "" {
		for i, m := range fs.window {
			if m.ID == targetID {
				idx = i
				break
			}
		}
	}

	var rewound []*geminiMessage
	if idx >= 0 {
		rewound = fs.window[idx:]
		fs.window = fs.window[:idx]
	} else {
		rewound = fs.window
		fs.window = nil
	}

	// Recompute bufferedBytes for remaining window.
	remainingBytes := 0
	for _, m := range fs.window {
		remainingBytes += m.ApproxBytes
	}
	fs.bufferedBytes = remainingBytes

	if len(rewound) == 0 {
		return nil
	}

	sess := fs.ensureSession()
	sess.AddStat("rewound_messages", len(rewound))
	for _, m := range rewound {
		if m.ID != "" {
			fs.recordRewoundID(sess, m.ID, m.Timestamp, m.Tokens, m.RewindGen)
		}
		if m.Type == "gemini" && m.Tokens != nil {
			if _, err := fs.emitUsageForMessage(sess, m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (fs *fileState) recordRewoundID(sess *kit.Session, id, ts string, tok *geminiTokens, rewindGen int) {
	rec, exists := fs.rewoundInfo[id]
	if !exists {
		if len(fs.rewoundInfo) >= maxRewoundIDTrack && len(fs.rewoundOrder) > 0 {
			evict := fs.rewoundOrder[0]
			fs.rewoundOrder = fs.rewoundOrder[1:]
			delete(fs.rewoundInfo, evict)
			sess.AddStat("rewound_copies_evicted", 1)
		}
		fs.rewoundOrder = append(fs.rewoundOrder, id)
	}
	rec.count++
	fp := makeTokenFingerprint(tok)
	if _, already := rec.findCopy(ts, fp); !already {
		if len(rec.copies) >= maxRewoundCopiesPerID {
			rec.copies = rec.copies[1:]
			sess.AddStat("rewound_copies_evicted", 1)
		}
		rec.copies = append(rec.copies, rewoundCopy{
			ts:        ts,
			tok:       fp,
			rewindGen: rewindGen,
		})
	}
	fs.rewoundInfo[id] = rec
}

func (fs *fileState) evictIfOverBudget() error {
	for len(fs.window) > maxBufferedMessages || (len(fs.window) > 1 && fs.bufferedBytes > maxBufferedBytes) {
		oldest := fs.window[0]
		fs.window[0] = nil
		fs.window = fs.window[1:]
		fs.bufferedBytes -= oldest.ApproxBytes
		if fs.bufferedBytes < 0 {
			fs.bufferedBytes = 0
		}
		if err := fs.flushMessage(oldest); err != nil {
			return err
		}
	}
	return nil
}

func (fs *fileState) flushAll() error {
	win := fs.window
	fs.window = nil
	fs.bufferedBytes = 0
	for i, m := range win {
		win[i] = nil
		if err := fs.flushMessage(m); err != nil {
			return err
		}
	}
	return nil
}

func (fs *fileState) flushMessage(m *geminiMessage) error {
	if m == nil {
		return nil
	}
	sess := fs.ensureSession()

	// Cross-generation step deduplication when the same message ID + rewind
	// generation already emitted a step for this session.
	stepKey := ""
	if m.ID != "" {
		stepKey = m.ID
		if m.RewindGen > 0 {
			stepKey = m.ID + ":rw" + strconv.Itoa(m.RewindGen)
		}
	}

	switch m.Type {
	case "user":
		// Skip pure functionResponse user records when there is no user text
		// (their results are already attached to the preceding gemini step's
		// toolCalls observation).
		if strings.TrimSpace(m.Text) == "" && m.HasFuncResponseOnly {
			return nil
		}
		if m.Text == "" {
			return nil
		}
		if fs.alreadyEmittedStep(sess.SessionID, stepKey) {
			return nil
		}
		if fs.emV2 != nil {
			return fs.emitUserStepV2(sess.SessionID, m)
		}
		step := &atifv18.Step{
			StepID:    fs.em.Sessions().NextStepID(sess.SessionID),
			Timestamp: kit.OptStrPtr(m.Timestamp),
			Source:    "user",
			Message:   atifv18.TextMessage(m.Text),
		}
		return fs.em.EmitStep(sess.SessionID, step)

	case "info", "warning", "error":
		if m.Text == "" {
			return nil
		}
		if fs.alreadyEmittedStep(sess.SessionID, stepKey) {
			return nil
		}
		if fs.emV2 != nil {
			return fs.emitSystemStepV2(sess.SessionID, m)
		}
		step := &atifv18.Step{
			StepID:    fs.em.Sessions().NextStepID(sess.SessionID),
			Timestamp: kit.OptStrPtr(m.Timestamp),
			Source:    "system",
			Message:   atifv18.TextMessage(m.Text),
		}
		return fs.em.EmitStep(sess.SessionID, step)

	case "compaction", "compression":
		if fs.emV2 == nil {
			return nil
		}
		if fs.alreadyEmittedStep(sess.SessionID, stepKey) {
			return nil
		}
		return fs.emitCompactionStepV2(sess.SessionID, m)

	case "gemini":
		var usageRec *telemetrycontract.UsageRecordInput
		if m.Tokens != nil {
			var err error
			usageRec, err = fs.emitUsageForMessage(sess, m)
			if err != nil {
				return err
			}
		}

		if m.Text == "" && m.Reasoning == "" && len(m.ToolCalls) == 0 && m.Tokens == nil {
			return nil
		}
		if fs.alreadyEmittedStep(sess.SessionID, stepKey) {
			return nil
		}
		if fs.emV2 != nil {
			return fs.emitGeminiStepV2(sess.SessionID, m, usageRec)
		}

		step := &atifv18.Step{
			StepID:           fs.em.Sessions().NextStepID(sess.SessionID),
			Timestamp:        kit.OptStrPtr(m.Timestamp),
			Source:           "agent",
			ModelName:        kit.OptStrPtr(m.Model),
			Message:          atifv18.TextMessage(m.Text),
			ReasoningContent: kit.OptStrPtr(m.Reasoning),
		}

		if len(m.ToolCalls) > 0 {
			tcs := make([]atifv18.ToolCall, 0, len(m.ToolCalls))
			var obsResults []atifv18.ObservationResult
			for _, tc := range m.ToolCalls {
				args := tc.Args
				if args == nil {
					args = map[string]any{}
				}
				tcs = append(tcs, atifv18.ToolCall{
					ToolCallID:   tc.ID,
					FunctionName: tc.Name,
					Arguments:    args,
				})
				if tc.HasRes {
					srcID := tc.ID
					obsContent := atifv18.TextMessage(tc.Result)
					obsResults = append(obsResults, atifv18.ObservationResult{
						SourceCallID: &srcID,
						Content:      &obsContent,
					})
				}
			}
			step.ToolCalls = tcs
			if len(obsResults) > 0 {
				step.Observation = &atifv18.Observation{
					Results: obsResults,
				}
			}
		}

		if m.Tokens != nil || m.Model != "" {
			one := 1
			step.LLMCallCount = &one
		}

		if usageRec != nil && usageRec.TokenStatus != telemetrycontract.TokenStatusMalformed {
			step.Metrics = buildATIFMetrics(usageRec)
		}

		return fs.em.EmitStep(sess.SessionID, step)

	default:
		return nil
	}
}

func (fs *fileState) alreadyEmittedStep(normSID, stepKey string) bool {
	if stepKey == "" {
		return false
	}
	set, ok := fs.emittedSteps[normSID]
	if !ok {
		set = kit.NewBoundedSet(maxEmittedStepIDTrack)
		fs.emittedSteps[normSID] = set
	}
	if set.Has(stepKey) {
		return true
	}
	set.Add(stepKey)
	return false
}

// emitUsageForMessage converts a gemini message's tokens into a canonical
// UsageRecordInput matching Scion Track 1 (geminiCLIUsageRule) and emits it.
func (fs *fileState) emitUsageForMessage(sess *kit.Session, m *geminiMessage) (*telemetrycontract.UsageRecordInput, error) {
	if m.Tokens == nil {
		return nil, nil
	}
	if m.Timestamp == "" {
		sess.RecordParseError("gemini usage record missing valid RFC3339 timestamp")
		return nil, nil
	}

	model, modelSource := kit.ResolveModel(m.Model)
	if m.Model != "" && sess.DefaultModel == "" {
		sess.DefaultModel = m.Model
	}

	dedupeKey := fs.buildDedupeKey(sess.SessionID, m)
	rec := telemetrycontract.UsageRecordInput{
		SessionID:   sess.SessionID,
		DedupeKey:   dedupeKey,
		EventTS:     m.Timestamp,
		Model:       model,
		ModelSource: modelSource,
		Status:      telemetrycontract.UsageRecordStatusOK,
		Calls:       1,
	}
	if sess.IsSubagent {
		rec.IsSubagent = true
		rec.SubagentID = sess.SubagentID
	}

	mapGeminiTokens(&rec, m.Tokens, fs.effectiveVersion())

	if err := fs.emitUsage(rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (fs *fileState) buildDedupeKey(normSID string, m *geminiMessage) string {
	if m.ID != "" {
		if m.RewindGen > 0 {
			return kit.BuildDedupeKey(HarnessName, normSID, m.ID, "rw"+strconv.Itoa(m.RewindGen))
		}
		return kit.BuildDedupeKey(HarnessName, normSID, m.ID)
	}
	return kit.BuildDedupeKey(
		HarnessName,
		normSID,
		"ord",
		fs.pathHash,
		strconv.Itoa(fs.generation),
		strconv.Itoa(m.FileOrdinal),
	)
}

// mapGeminiTokens applies Scion Track 1's canonical Gemini CLI token mapping
// (pkg/sciontool/telemetry/usage.go:geminiCLIUsageRule):
//   - Input = tokens.input - tokens.cached + tokens.tool (guarded)
//   - Output = tokens.output + tokens.thoughts (guarded)
//   - CacheRead = tokens.cached
//   - Reasoning = tokens.thoughts
//   - CacheWrite = nil (Gemini has no cache-write token count)
func mapGeminiTokens(rec *telemetrycontract.UsageRecordInput, tok *geminiTokens, version string) {
	// Check for negative values on any present token channel.
	for _, p := range []*int64{tok.Input, tok.Output, tok.Cached, tok.Thoughts, tok.Tool} {
		if p != nil && *p < 0 {
			rec.TokenStatus = telemetrycontract.TokenStatusMalformed
			return
		}
	}

	cached := kit.PtrVal(tok.Cached)
	toolPrompt := kit.PtrVal(tok.Tool)
	thoughts := kit.PtrVal(tok.Thoughts)

	// Guard cached <= prompt.
	if tok.Cached != nil && cached > 0 {
		if tok.Input == nil || cached > *tok.Input {
			rec.TokenStatus = telemetrycontract.TokenStatusMalformed
			return
		}
	}

	// Guard int64 overflow on derived sums.
	if tok.Input != nil {
		netInput := *tok.Input - cached
		if toolPrompt > math.MaxInt64-netInput {
			rec.TokenStatus = telemetrycontract.TokenStatusMalformed
			return
		}
		inVal := netInput + toolPrompt
		rec.Input = &inVal
		rec.InputDerivation = telemetrycontract.InputDerivationDerived
	} else if tok.Tool != nil {
		inVal := toolPrompt
		rec.Input = &inVal
		rec.InputDerivation = telemetrycontract.InputDerivationDerived
	}

	if tok.Output != nil || tok.Thoughts != nil {
		candidates := kit.PtrVal(tok.Output)
		if thoughts > math.MaxInt64-candidates {
			rec.Input = nil
			rec.InputDerivation = ""
			rec.TokenStatus = telemetrycontract.TokenStatusMalformed
			return
		}
		outVal := candidates + thoughts
		rec.Output = &outVal
	}

	if tok.Cached != nil {
		c := cached
		rec.CacheRead = &c
	}
	if tok.Thoughts != nil {
		th := thoughts
		rec.Reasoning = &th
	}
	// CacheWrite is always nil for Gemini CLI.
	rec.CacheWrite = nil

	switch {
	case rec.Input != nil && rec.Output != nil:
		rec.TokenStatus = telemetrycontract.TokenStatusReported
	case rec.Input != nil || rec.Output != nil || rec.CacheRead != nil || rec.Reasoning != nil:
		rec.TokenStatus = telemetrycontract.TokenStatusPartial
	default:
		rec.TokenStatus = telemetrycontract.TokenStatusNotReported
	}

	// Version gate: unverified for unknown non-empty Gemini CLI versions.
	if version != "" && !kit.IsTestedHarnessVersion(version, testedGeminiCLIVersionPatterns) {
		if rec.TokenStatus == telemetrycontract.TokenStatusReported || rec.TokenStatus == telemetrycontract.TokenStatusPartial {
			rec.TokenStatus = telemetrycontract.TokenStatusUnverified
		}
	}
}

func buildATIFMetrics(rec *telemetrycontract.UsageRecordInput) *atifv18.Metrics {
	if rec == nil {
		return nil
	}
	m := &atifv18.Metrics{}
	hasAny := false

	if rec.Input != nil || rec.CacheRead != nil {
		inVal := kit.PtrVal(rec.Input)
		crVal := kit.PtrVal(rec.CacheRead)
		if crVal <= math.MaxInt64-inVal {
			pt := inVal + crVal
			m.PromptTokens = &pt
			hasAny = true
		}
	}
	if rec.Output != nil {
		v := *rec.Output
		m.CompletionTokens = &v
		hasAny = true
	}
	if rec.CacheRead != nil {
		v := *rec.CacheRead
		m.CachedTokens = &v
		hasAny = true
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
	if rec.Reasoning != nil {
		scionExtra["reasoning"] = *rec.Reasoning
	}
	if rec.InputDerivation != "" {
		scionExtra["input_derivation"] = rec.InputDerivation
	}
	if rec.TokenStatus != "" {
		scionExtra["token_status"] = rec.TokenStatus
	}
	if rec.DedupeKey != "" {
		scionExtra["dedupe_key"] = rec.DedupeKey
	}
	if len(scionExtra) > 0 {
		m.Extra = map[string]any{"scion": scionExtra}
		hasAny = true
	}
	if !hasAny {
		return nil
	}
	return m
}

// extractContent decodes Gemini CLI message content, which may be a plain JSON
// string or an array of part objects (e.g. {"text":"..."}, {"functionResponse":...}).
// Returns (joinedText, hasFuncResponseOnly).
func extractContent(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			s, _ = kit.TruncateText(s, maxMessageTextBytes)
			return s, false
		}
		return "", false
	}
	if trimmed[0] == '[' {
		var parts []json.RawMessage
		if !kit.DecodeJSONArrayIfArray(trimmed, &parts) {
			return "", false
		}
		var texts []string
		totalBytes := 0
		sawFuncResp := false
		for _, p := range parts {
			pt := bytes.TrimSpace(p)
			if len(pt) == 0 {
				continue
			}
			if pt[0] == '"' {
				var s string
				if err := json.Unmarshal(pt, &s); err == nil && s != "" {
					if totalBytes < maxMessageTextBytes {
						s, _ = kit.TruncateText(s, maxMessageTextBytes-totalBytes)
						texts = append(texts, s)
						totalBytes += len(s)
					}
				}
				continue
			}
			if pt[0] == '{' {
				var obj struct {
					Text             kit.FlexString  `json:"text"`
					FunctionResponse json.RawMessage `json:"functionResponse"`
				}
				if err := json.Unmarshal(pt, &obj); err == nil {
					if len(bytes.TrimSpace(obj.FunctionResponse)) > 0 && !bytes.Equal(bytes.TrimSpace(obj.FunctionResponse), []byte("null")) {
						sawFuncResp = true
					}
					if t := string(obj.Text); t != "" && totalBytes < maxMessageTextBytes {
						t, _ = kit.TruncateText(t, maxMessageTextBytes-totalBytes)
						texts = append(texts, t)
						totalBytes += len(t)
					}
				}
			}
		}
		joined := strings.Join(texts, "\n")
		joined, _ = kit.TruncateText(joined, maxMessageTextBytes)
		return joined, sawFuncResp && strings.TrimSpace(joined) == ""
	}
	return "", false
}

// extractThoughts formats Gemini CLI thoughts array into ATIF reasoning_content.
func extractThoughts(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return ""
	}
	var thoughts []rawThought
	if !kit.DecodeJSONArrayIfArray(trimmed, &thoughts) || len(thoughts) == 0 {
		return ""
	}
	if len(thoughts) > maxThoughtsPerMessage {
		thoughts = thoughts[:maxThoughtsPerMessage]
	}
	var parts []string
	totalBytes := 0
	for _, th := range thoughts {
		subj := strings.TrimSpace(string(th.Subject))
		desc := strings.TrimSpace(string(th.Description))
		var piece string
		switch {
		case subj != "" && desc != "":
			piece = "[" + subj + "] " + desc
		case desc != "":
			piece = desc
		case subj != "":
			piece = subj
		default:
			continue
		}
		piece, _ = kit.TruncateText(piece, maxThoughtTextBytes)
		if totalBytes+len(piece) > maxMessageTextBytes {
			rem := maxMessageTextBytes - totalBytes
			if rem > 32 {
				piece, _ = kit.TruncateText(piece, rem)
				parts = append(parts, piece)
			}
			break
		}
		parts = append(parts, piece)
		totalBytes += len(piece)
	}
	return strings.Join(parts, "\n\n")
}

// extractToolCalls decodes Gemini CLI toolCalls array into bounded geminiToolCall
// entries, including extracted observation results from toolCalls[].result or
// resultDisplay. Oversized tool arguments (> maxToolArgsBytes) are replaced
// with a compact truncation marker without decoding into a Go map so hostile
// multi-MiB argument objects cannot amplify heap usage.
func extractToolCalls(raw json.RawMessage) ([]geminiToolCall, int) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, 0
	}
	var raws []rawToolCall
	if !kit.DecodeJSONArrayIfArray(trimmed, &raws) || len(raws) == 0 {
		return nil, 0
	}
	if len(raws) > maxToolCallsPerMessage {
		raws = raws[:maxToolCallsPerMessage]
	}
	out := make([]geminiToolCall, 0, len(raws))
	truncArgs := 0
	for i, rtc := range raws {
		name := kit.CapIdentifier(strings.TrimSpace(string(rtc.Name)), kit.DefaultMaxIdentifierBytes)
		if name == "" {
			name = "unknown_tool"
		}
		tcID := kit.CapIdentifier(strings.TrimSpace(string(rtc.ID)), kit.DefaultMaxIdentifierBytes)
		if tcID == "" {
			tcID = fmt.Sprintf("call_%d", i+1)
		}
		args := map[string]any{}
		trimmedArgs := bytes.TrimSpace(rtc.Args)
		approxArgsB := 0
		if len(trimmedArgs) > maxToolArgsBytes {
			preview, _ := kit.TruncateText(string(trimmedArgs), maxToolArgsPreviewBytes)
			args = map[string]any{
				"_truncated":      true,
				"_original_bytes": len(trimmedArgs),
				"_preview":        preview,
			}
			approxArgsB = len(preview) + 128
			truncArgs++
		} else if len(trimmedArgs) > 0 {
			if !kit.DecodeJSONObjectIfObject(trimmedArgs, &args) {
				args = map[string]any{}
			} else {
				// Account conservatively for decoded map/string overhead (~4x raw JSON).
				approxArgsB = len(trimmedArgs) * 4
			}
		}

		resText, hasRes := extractToolResult(rtc.Result, rtc.ResultDisplay)
		approxB := len(tcID) + len(name) + len(resText) + approxArgsB + 64
		out = append(out, geminiToolCall{
			ID:        tcID,
			Name:      name,
			Args:      args,
			Result:    resText,
			HasRes:    hasRes,
			Status:    strings.TrimSpace(string(rtc.Status)),
			Timestamp: kit.NormalizeTimestampStrict(string(rtc.Timestamp)),
			ApproxB:   approxB,
		})
	}
	return out, truncArgs
}

func extractToolResult(resultRaw, displayRaw json.RawMessage) (string, bool) {
	if text, ok := parseToolResultJSON(resultRaw); ok {
		text, _ = kit.TruncateText(text, maxToolResultBytes)
		return text, true
	}
	if text, ok := parseToolResultJSON(displayRaw); ok {
		text, _ = kit.TruncateText(text, maxToolResultBytes)
		return text, true
	}
	return "", false
}

func parseToolResultJSON(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, true
		}
		return "", false
	}
	if trimmed[0] == '[' {
		var elems []json.RawMessage
		if !kit.DecodeJSONArrayIfArray(trimmed, &elems) || len(elems) == 0 {
			return "", false
		}
		var parts []string
		for _, el := range elems {
			et := bytes.TrimSpace(el)
			if len(et) == 0 {
				continue
			}
			if et[0] == '"' {
				var s string
				if err := json.Unmarshal(et, &s); err == nil {
					parts = append(parts, s)
				}
				continue
			}
			if et[0] == '{' {
				var item struct {
					Text             kit.FlexString  `json:"text"`
					FunctionResponse json.RawMessage `json:"functionResponse"`
				}
				if err := json.Unmarshal(et, &item); err == nil {
					if len(bytes.TrimSpace(item.FunctionResponse)) > 0 && !bytes.Equal(bytes.TrimSpace(item.FunctionResponse), []byte("null")) {
						var fr struct {
							Response json.RawMessage `json:"response"`
						}
						if kit.DecodeJSONObjectIfObject(item.FunctionResponse, &fr) && len(bytes.TrimSpace(fr.Response)) > 0 {
							parts = append(parts, extractResponsePayload(fr.Response))
							continue
						}
					}
					if string(item.Text) != "" {
						parts = append(parts, string(item.Text))
						continue
					}
				}
				parts = append(parts, string(et))
			}
		}
		if len(parts) == 0 {
			return "", false
		}
		return strings.Join(parts, "\n"), true
	}
	if trimmed[0] == '{' {
		return extractResponsePayload(trimmed), true
	}
	return string(trimmed), true
}

func extractResponsePayload(raw json.RawMessage) string {
	var obj map[string]any
	if !kit.DecodeJSONObjectIfObject(raw, &obj) {
		return string(bytes.TrimSpace(raw))
	}
	if out, ok := obj["output"]; ok && out != nil {
		return kit.StringifyValue(out)
	}
	if errVal, ok := obj["error"]; ok && errVal != nil {
		return kit.StringifyValue(errVal)
	}
	if res, ok := obj["result"]; ok && res != nil {
		return kit.StringifyValue(res)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return string(bytes.TrimSpace(raw))
	}
	return string(b)
}

func extractTokens(raw json.RawMessage) *geminiTokens {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var rt rawTokens
	if err := json.Unmarshal(trimmed, &rt); err != nil {
		return nil
	}
	return &geminiTokens{
		Input:    rt.Input.Val,
		Output:   rt.Output.Val,
		Cached:   rt.Cached.Val,
		Thoughts: rt.Thoughts.Val,
		Tool:     rt.Tool.Val,
		Total:    rt.Total.Val,
	}
}

func hasRewindToKey(trimmed []byte) bool {
	if !bytes.Contains(trimmed, []byte(`"$rewindTo"`)) {
		return false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return false
	}
	_, ok := m["$rewindTo"]
	return ok
}

func fallbackSessionIDFromPath(relPath string) string {
	base := path.Base(relPath)
	base = strings.TrimSuffix(base, ".jsonl")
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == "/" {
		return kit.DefaultUnknownSessionID
	}
	return base
}

// readLineCapped reads one newline-delimited line from br up to maxBytes.
// If the line exceeds maxBytes, it drains through the next '\n' (or EOF) and
// returns tooLong=true without retaining the oversized bytes.
func readLineCapped(br *bufio.Reader, maxBytes int) (line []byte, hasNewline bool, tooLong bool, err error) {
	var buf []byte
	for {
		frag, readErr := br.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			if !tooLong {
				if len(buf)+len(frag) > maxBytes {
					tooLong = true
					buf = nil
				} else {
					buf = append(buf, frag...)
				}
			}
			continue
		}
		if len(frag) > 0 {
			if frag[len(frag)-1] == '\n' {
				hasNewline = true
				frag = frag[:len(frag)-1]
				if len(frag) > 0 && frag[len(frag)-1] == '\r' {
					frag = frag[:len(frag)-1]
				}
			}
			if !tooLong {
				if len(buf)+len(frag) > maxBytes {
					tooLong = true
					buf = nil
				} else {
					buf = append(buf, frag...)
				}
			}
		}
		return buf, hasNewline, tooLong, readErr
	}
}
