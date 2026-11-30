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

// Package pi implements the whole-run, streaming, deterministic Track 2 L1
// Go converter for Pi coding agent native session transcripts
// (.pi/agent/sessions/**/*.jsonl).
//
// Pi sessions are append-only JSONL trees with (id, parentId) edges.
// Following the Track 2 contract and Harbor pi.py semantics:
//   - Tier A usage_records scan ALL lines in every file (including abandoned
//     branches, toolResult messages carrying usage, compaction, and
//     branch_summary entries) because abandoned branches still incurred spend.
//   - Tier B ATIF-v1.8 steps follow the active root-to-leaf parentId path.
//   - Built on pkg/trajectory/convert/kit so all Track 2 L1 output invariants
//     (<= 1 MiB lines, L1 + ATIF-v1.8 schema validity, run-wide dedupe_key
//     uniqueness, single session_meta per session, 256-byte session_id cap,
//     10,000 sessions/run cap, strict timestamps, O(requests) memory) hold by
//     construction.
package pi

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
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// HarnessName is the canonical harness identifier for Pi.
	HarnessName = "pi"
	// ParserVersion is the Track 2 L1 parser version emitted by this converter.
	ParserVersion = "pi-1"
	// AgentName is the ATIF agent.name emitted in session_meta.
	AgentName = "pi"

	// maxNonSeekableBufferBytes bounds how much of a non-seekable io.Reader is
	// buffered in RAM to support two-pass active-branch resolution. Streams
	// larger than this threshold (e.g. 25–200 MiB synthetic benchmarks) switch
	// to single-pass linear streaming with O(1) body memory. Seekable inputs
	// (*os.File in convjob, *bytes.Reader in tests) always use two-pass
	// streaming with zero body buffering.
	maxNonSeekableBufferBytes = 4 << 20 // 4 MiB

	// maxPendingToolCalls caps tool calls attached to one open assistant step.
	maxPendingToolCalls = 64
	// maxPendingObservations caps toolResult observations attached to one open
	// assistant step.
	maxPendingObservations = 64
	// maxLineReadBytes caps a single JSONL line read into memory before it is
	// skipped as an oversized parse error.
	maxLineReadBytes = 32 << 20 // 32 MiB
	// maxCostUSD guards against float64->int64 micro-dollar overflow.
	maxCostUSD = 1e12
	// seenATIFEntryIDCap bounds the per-session FIFO set of already-emitted
	// entry IDs used to prevent duplicate ATIF steps across multi-generation
	// replays while keeping memory strictly O(1) per session.
	seenATIFEntryIDCap = 8192
)

// testedPiVersionPatterns lists the pi version globs validated against this
// parser version (pinned PI_VERSION=1.3.0 in harnesses/pi/Dockerfile).
var testedPiVersionPatterns = []string{"1.3.*"}

var defaultSessionStatKeys = []string{
	"lines_read",
	"partial_trailing_lines",
	"abandoned_branch_entries_skipped",
}

func init() {
	convert.Register(New())
}

// Converter implements convert.Converter for Pi session JSONL files.
type Converter struct{}

// New returns a stateless Pi trajectory converter.
func New() *Converter { return &Converter{} }

// Harness returns "pi".
func (*Converter) Harness() string { return HarnessName }

// ParserVersion returns "pi-1".
func (*Converter) ParserVersion() string { return ParserVersion }

// --- Native Pi JSONL wire types (type-tolerant via kit.Flex*) ---

type rawEntry struct {
	Type          kit.FlexString   `json:"type"`
	ID            kit.FlexString   `json:"id"`
	ParentID      kit.FlexString   `json:"parentId"`
	Timestamp     json.RawMessage  `json:"timestamp"`
	Provider      kit.FlexString   `json:"provider"`
	ModelID       kit.FlexString   `json:"modelId"`
	Model         kit.FlexString   `json:"model"`
	ResponseModel kit.FlexString   `json:"responseModel"`
	Summary       kit.FlexString   `json:"summary"`
	TokensBefore  kit.FlexInt64Ptr `json:"tokensBefore"`
	FromID        kit.FlexString   `json:"fromId"`
	CustomType    kit.FlexString   `json:"customType"`
	Content       json.RawMessage  `json:"content"`
	Message       json.RawMessage  `json:"message"`
	Usage         json.RawMessage  `json:"usage"`
	ParentSession kit.FlexString   `json:"parentSession"`
}

type rawMessage struct {
	Role          kit.FlexString  `json:"role"`
	Content       json.RawMessage `json:"content"`
	Provider      kit.FlexString  `json:"provider"`
	Model         kit.FlexString  `json:"model"`
	ResponseModel kit.FlexString  `json:"responseModel"`
	ResponseID    kit.FlexString  `json:"responseId"`
	StopReason    kit.FlexString  `json:"stopReason"`
	ErrorMessage  kit.FlexString  `json:"errorMessage"`
	Timestamp     json.RawMessage `json:"timestamp"`
	ToolCallID    kit.FlexString  `json:"toolCallId"`
	ToolName      kit.FlexString  `json:"toolName"`
	IsError       kit.FlexBool    `json:"isError"`
	Usage         json.RawMessage `json:"usage"`
}

type rawUsage struct {
	Input       kit.FlexInt64Ptr `json:"input"`
	Output      kit.FlexInt64Ptr `json:"output"`
	CacheRead   kit.FlexInt64Ptr `json:"cacheRead"`
	CacheWrite  kit.FlexInt64Ptr `json:"cacheWrite"`
	Reasoning   kit.FlexInt64Ptr `json:"reasoning"`
	TotalTokens kit.FlexInt64Ptr `json:"totalTokens"`
	Cost        json.RawMessage  `json:"cost"`
}

type rawCost struct {
	Total kit.FlexFloat64Ptr `json:"total"`
}

type rawContentBlock struct {
	Type      kit.FlexString  `json:"type"`
	Text      kit.FlexString  `json:"text"`
	Thinking  kit.FlexString  `json:"thinking"`
	ID        kit.FlexString  `json:"id"`
	Name      kit.FlexString  `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
}

// Convert transforms one run's Pi session JSONL files into canonical Track 2
// usage_record, atif_step, and session_meta records.
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	if emit == nil {
		return fmt.Errorf("pi converter: emit callback is nil")
	}

	explicitVer := kit.CapIdentifier(strings.TrimSpace(in.HarnessVersion), kit.DefaultMaxIdentifierBytes)
	forceUnverified := explicitVer != "" && !kit.IsTestedHarnessVersion(explicitVer, testedPiVersionPatterns)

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
	seenATIFBySess := make(map[string]*kit.BoundedSet)
	for _, f := range files {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if f.Reader == nil {
			continue
		}
		if err := convertFile(ctx, f, em, forceUnverified, seenATIFBySess); err != nil {
			return err
		}
	}

	return em.EmitAllSessionMeta(explicitVer, defaultSessionStatKeys)
}

func convertFile(ctx context.Context, f convert.File, em *kit.Emitter, forceUnverified bool, seenATIFBySess map[string]*kit.BoundedSet) error {
	if rs, ok := f.Reader.(io.ReadSeeker); ok {
		return convertSeekableFile(ctx, f.NativeRelativePath, rs, em, forceUnverified, seenATIFBySess)
	}

	// Non-seekable io.Reader: buffer up to maxNonSeekableBufferBytes. If EOF is
	// reached within the budget, run the exact two-pass active-branch path.
	// Otherwise fall back to single-pass linear streaming so large streams stay
	// strictly O(requests) with O(1) body memory.
	lr := io.LimitReader(f.Reader, maxNonSeekableBufferBytes+1)
	prefix, err := io.ReadAll(lr)
	if err != nil {
		return fmt.Errorf("pi converter: read %s: %w", f.NativeRelativePath, err)
	}
	if int64(len(prefix)) <= maxNonSeekableBufferBytes {
		return convertSeekableFile(ctx, f.NativeRelativePath, bytes.NewReader(prefix), em, forceUnverified, seenATIFBySess)
	}

	combined := io.MultiReader(bytes.NewReader(prefix), f.Reader)
	return convertStreamingLinear(ctx, f.NativeRelativePath, combined, em, forceUnverified, seenATIFBySess)
}

// convertSeekableFile runs Pass 1 (all-lines usage_records + branch detection)
// and Pass 2 (active-branch ATIF steps). When no branching is detected, zero
// tree maps are allocated so memory remains strictly O(requests).
func convertSeekableFile(ctx context.Context, relPath string, rs io.ReadSeeker, em *kit.Emitter, forceUnverified bool, seenATIFBySess map[string]*kit.BoundedSet) error {
	startPos, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("pi converter: seek %s: %w", relPath, err)
	}

	// Pass 1: emit usage_records for ALL lines, track session metadata, record
	// parse errors, and detect whether any parentId branching occurs.
	p1, err := runPass1UsageAndDetectBranch(ctx, relPath, rs, em, forceUnverified)
	if err != nil {
		return err
	}
	if p1.sess == nil {
		return nil
	}

	var active *lineBitset
	if p1.hasBranch {
		if _, err := rs.Seek(startPos, io.SeekStart); err != nil {
			return fmt.Errorf("pi converter: rewind %s for tree pass: %w", relPath, err)
		}
		active, err = buildActiveLineBitset(ctx, rs, p1.totalLines)
		if err != nil {
			return err
		}
	}

	// Pass 2: emit ATIF-v1.8 steps along the active root-to-leaf path.
	if _, err := rs.Seek(startPos, io.SeekStart); err != nil {
		return fmt.Errorf("pi converter: rewind %s for ATIF pass: %w", relPath, err)
	}
	return runPass2ATIF(ctx, relPath, rs, em, p1.sess, active, forceUnverified, seenATIFBySess)
}

type pass1Result struct {
	sess       *kit.Session
	hasBranch  bool
	totalLines int
}

func runPass1UsageAndDetectBranch(
	ctx context.Context,
	relPath string,
	r io.Reader,
	em *kit.Emitter,
	forceUnverified bool,
) (pass1Result, error) {
	var res pass1Result
	br := bufio.NewReaderSize(r, 64*1024)
	fallbackSID := deriveSessionIDFromPath(relPath)

	var (
		currentModel string
		prevEntryID  string
		sawEntryID   bool
		lineIdx      int
	)

	ensureSess := func(rawSID string) *kit.Session {
		if res.sess != nil {
			return res.sess
		}
		if rawSID == "" {
			rawSID = fallbackSID
		}
		res.sess = em.Sessions().Ensure(rawSID, relPath, false, "", "")
		return res.sess
	}

	for {
		if ctx != nil && ctx.Err() != nil {
			return res, ctx.Err()
		}
		line, partial, tooLong, err := readLine(br, maxLineReadBytes)
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil && err != io.EOF {
			return res, fmt.Errorf("pi converter: read %s: %w", relPath, err)
		}
		lineIdx++
		res.totalLines = lineIdx

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err == io.EOF {
				break
			}
			continue
		}

		if tooLong {
			s := ensureSess("")
			s.AddStat("lines_read", 1)
			s.RecordParseError(fmt.Sprintf("line %d exceeds %d byte limit", lineIdx, maxLineReadBytes))
			if err == io.EOF {
				break
			}
			continue
		}

		var entry rawEntry
		if uerr := json.Unmarshal(trimmed, &entry); uerr != nil {
			s := ensureSess("")
			s.AddStat("lines_read", 1)
			if partial {
				s.AddStat("partial_trailing_lines", 1)
			}
			s.RecordParseError(fmt.Sprintf("line %d: %v", lineIdx, uerr))
			if err == io.EOF {
				break
			}
			continue
		}

		entryType := strings.TrimSpace(string(entry.Type))
		entryID := kit.CapIdentifier(strings.TrimSpace(string(entry.ID)), kit.DefaultMaxIdentifierBytes)
		parentID := kit.CapIdentifier(strings.TrimSpace(string(entry.ParentID)), kit.DefaultMaxIdentifierBytes)

		if entryType == "session" && res.sess == nil && entryID != "" {
			ensureSess(entryID)
		}
		sess := ensureSess("")
		sess.AddStat("lines_read", 1)
		if partial {
			sess.AddStat("partial_trailing_lines", 1)
		}

		// Track whether the session tree branches.
		if entryType != "session" && entryID != "" {
			if sawEntryID {
				if parentID != prevEntryID {
					res.hasBranch = true
				}
			}
			prevEntryID = entryID
			sawEntryID = true
		}

		switch entryType {
		case "model_change":
			if m := resolveProviderModel(string(entry.Provider), string(entry.ModelID), ""); m != "" {
				currentModel = m
				if sess.DefaultModel == "" {
					sess.DefaultModel = m
				}
			}

		case "message":
			var msg rawMessage
			if !kit.DecodeJSONObjectIfObject(entry.Message, &msg) {
				if err == io.EOF {
					break
				}
				continue
			}
			if emitErr := maybeEmitMessageUsage(em, sess, &entry, &msg, lineIdx, currentModel, forceUnverified); emitErr != nil {
				return res, emitErr
			}

		case "compaction", "branch_summary", "custom_message":
			if emitErr := maybeEmitEntryUsage(em, sess, &entry, lineIdx, currentModel, forceUnverified); emitErr != nil {
				return res, emitErr
			}
		}

		if err == io.EOF {
			break
		}
	}

	return res, nil
}

// buildActiveLineBitset performs a lightweight tree-edge scan over a branched
// session file, storing only compact [16]byte ID hashes and int32 parent
// indices (no message bodies), then walks parentId pointers from the active
// leaf to the root to produce the active-line bitset.
func buildActiveLineBitset(ctx context.Context, r io.Reader, totalLines int) (*lineBitset, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	idToLine := make(map[[16]byte]int32, min(totalLines, 1024))
	parentOf := make([]int32, totalLines+1)
	for i := range parentOf {
		parentOf[i] = -1
	}

	var (
		lineIdx    int
		activeLeaf int32 = -1
	)

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		line, _, tooLong, err := readLine(br, maxLineReadBytes)
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		lineIdx++
		if lineIdx > totalLines {
			parentOf = append(parentOf, -1)
		}
		if tooLong {
			if err == io.EOF {
				break
			}
			continue
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err == io.EOF {
				break
			}
			continue
		}

		var meta struct {
			Type     kit.FlexString `json:"type"`
			ID       kit.FlexString `json:"id"`
			ParentID kit.FlexString `json:"parentId"`
		}
		if json.Unmarshal(trimmed, &meta) != nil {
			if err == io.EOF {
				break
			}
			continue
		}
		if strings.TrimSpace(string(meta.Type)) == "session" {
			if err == io.EOF {
				break
			}
			continue
		}
		entryID := kit.CapIdentifier(strings.TrimSpace(string(meta.ID)), kit.DefaultMaxIdentifierBytes)
		parentID := kit.CapIdentifier(strings.TrimSpace(string(meta.ParentID)), kit.DefaultMaxIdentifierBytes)
		if entryID == "" {
			if err == io.EOF {
				break
			}
			continue
		}
		if parentID != "" {
			if pLine, ok := idToLine[kit.HashKey16(parentID)]; ok {
				parentOf[lineIdx] = pLine
			}
		}
		idToLine[kit.HashKey16(entryID)] = int32(lineIdx)
		activeLeaf = int32(lineIdx)

		if err == io.EOF {
			break
		}
	}

	if activeLeaf < 0 {
		return nil, nil
	}

	bs := newLineBitset(len(parentOf))
	cur := activeLeaf
	for cur > 0 && int(cur) < len(parentOf) {
		if bs.has(int(cur)) {
			// Cycle guard.
			break
		}
		bs.set(int(cur))
		cur = parentOf[cur]
	}
	return bs, nil
}

func seenATIFSetFor(m map[string]*kit.BoundedSet, sid string) *kit.BoundedSet {
	if s, ok := m[sid]; ok {
		return s
	}
	s := kit.NewBoundedSet(seenATIFEntryIDCap)
	m[sid] = s
	return s
}

func runPass2ATIF(
	ctx context.Context,
	relPath string,
	r io.Reader,
	em *kit.Emitter,
	sess *kit.Session,
	active *lineBitset,
	forceUnverified bool,
	seenATIFBySess map[string]*kit.BoundedSet,
) error {
	br := bufio.NewReaderSize(r, 64*1024)
	state := &atifStreamState{
		em:              em,
		sess:            sess,
		forceUnverified: forceUnverified,
		seenEntryIDs:    seenATIFSetFor(seenATIFBySess, sess.SessionID),
	}

	lineIdx := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		line, _, tooLong, err := readLine(br, maxLineReadBytes)
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil && err != io.EOF {
			return fmt.Errorf("pi converter: read %s (ATIF pass): %w", relPath, err)
		}
		lineIdx++

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || tooLong {
			if err == io.EOF {
				break
			}
			continue
		}

		var entry rawEntry
		if json.Unmarshal(trimmed, &entry) != nil {
			if err == io.EOF {
				break
			}
			continue
		}

		entryType := strings.TrimSpace(string(entry.Type))
		if entryType == "session" {
			if err == io.EOF {
				break
			}
			continue
		}

		if active != nil && !active.has(lineIdx) {
			sess.AddStat("abandoned_branch_entries_skipped", 1)
			if err == io.EOF {
				break
			}
			continue
		}

		if err := state.processEntry(&entry, lineIdx); err != nil {
			return err
		}

		if err == io.EOF {
			break
		}
	}

	return state.flushPending()
}

// convertStreamingLinear handles large non-seekable streams (> 4 MiB) in a
// single pass, emitting usage_records and ATIF steps inline with O(1) body
// memory.
func convertStreamingLinear(
	ctx context.Context,
	relPath string,
	r io.Reader,
	em *kit.Emitter,
	forceUnverified bool,
	seenATIFBySess map[string]*kit.BoundedSet,
) error {
	br := bufio.NewReaderSize(r, 64*1024)
	fallbackSID := deriveSessionIDFromPath(relPath)

	var (
		sess         *kit.Session
		currentModel string
		atifState    *atifStreamState
		lineIdx      int
	)

	ensureSess := func(rawSID string) *kit.Session {
		if sess != nil {
			return sess
		}
		if rawSID == "" {
			rawSID = fallbackSID
		}
		sess = em.Sessions().Ensure(rawSID, relPath, false, "", "")
		atifState = &atifStreamState{
			em:              em,
			sess:            sess,
			forceUnverified: forceUnverified,
			seenEntryIDs:    seenATIFSetFor(seenATIFBySess, sess.SessionID),
		}
		return sess
	}

	for {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		line, partial, tooLong, err := readLine(br, maxLineReadBytes)
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil && err != io.EOF {
			return fmt.Errorf("pi converter: stream %s: %w", relPath, err)
		}
		lineIdx++

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err == io.EOF {
				break
			}
			continue
		}

		if tooLong {
			s := ensureSess("")
			s.AddStat("lines_read", 1)
			s.RecordParseError(fmt.Sprintf("line %d exceeds %d byte limit", lineIdx, maxLineReadBytes))
			if err == io.EOF {
				break
			}
			continue
		}

		var entry rawEntry
		if uerr := json.Unmarshal(trimmed, &entry); uerr != nil {
			s := ensureSess("")
			s.AddStat("lines_read", 1)
			if partial {
				s.AddStat("partial_trailing_lines", 1)
			}
			s.RecordParseError(fmt.Sprintf("line %d: %v", lineIdx, uerr))
			if err == io.EOF {
				break
			}
			continue
		}

		entryType := strings.TrimSpace(string(entry.Type))
		entryID := kit.CapIdentifier(strings.TrimSpace(string(entry.ID)), kit.DefaultMaxIdentifierBytes)
		if entryType == "session" && sess == nil && entryID != "" {
			ensureSess(entryID)
		}
		s := ensureSess("")
		s.AddStat("lines_read", 1)
		if partial {
			s.AddStat("partial_trailing_lines", 1)
		}

		switch entryType {
		case "model_change":
			if m := resolveProviderModel(string(entry.Provider), string(entry.ModelID), ""); m != "" {
				currentModel = m
				if s.DefaultModel == "" {
					s.DefaultModel = m
				}
			}
		case "message":
			var msg rawMessage
			if kit.DecodeJSONObjectIfObject(entry.Message, &msg) {
				if emitErr := maybeEmitMessageUsage(em, s, &entry, &msg, lineIdx, currentModel, forceUnverified); emitErr != nil {
					return emitErr
				}
			}
		case "compaction", "branch_summary", "custom_message":
			if emitErr := maybeEmitEntryUsage(em, s, &entry, lineIdx, currentModel, forceUnverified); emitErr != nil {
				return emitErr
			}
		}

		if entryType != "session" {
			if err := atifState.processEntry(&entry, lineIdx); err != nil {
				return err
			}
		}

		if err == io.EOF {
			break
		}
	}

	if atifState != nil {
		return atifState.flushPending()
	}
	return nil
}

// --- Usage extraction ---

type parsedUsage struct {
	input        *int64
	output       *int64
	cacheRead    *int64
	cacheWrite   *int64
	reasoning    *int64
	costUSD      *float64
	tokenStatus  string
	hasAnyData   bool
	contextInput *int64
	overflowed   bool
}

func decodeUsage(raw json.RawMessage, isError bool, forceUnverified bool) parsedUsage {
	var pu parsedUsage
	if !kit.HasNonNullJSON(raw) {
		pu.tokenStatus = telemetrycontract.TokenStatusNotReported
		if forceUnverified {
			pu.tokenStatus = telemetrycontract.TokenStatusUnverified
		}
		return pu
	}
	var u rawUsage
	if !kit.DecodeJSONObjectIfObject(raw, &u) {
		pu.tokenStatus = telemetrycontract.TokenStatusNotReported
		if forceUnverified {
			pu.tokenStatus = telemetrycontract.TokenStatusUnverified
		}
		return pu
	}

	in := kit.NonNegPtr(u.Input.Val)
	out := kit.NonNegPtr(u.Output.Val)
	cr := kit.NonNegPtr(u.CacheRead.Val)
	cw := kit.NonNegPtr(u.CacheWrite.Val)
	reas := kit.NonNegPtr(u.Reasoning.Val)

	// Clamp reasoning <= output per fact sheet §3.3 (t3code invariant).
	if reas != nil && out != nil && *reas > *out {
		clamped := *out
		reas = &clamped
	}

	var costUSD *float64
	if kit.HasNonNullJSON(u.Cost) {
		var rc rawCost
		if kit.DecodeJSONObjectIfObject(u.Cost, &rc) && rc.Total.Val != nil {
			v := *rc.Total.Val
			if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v <= maxCostUSD {
				costUSD = &v
			}
		}
	}

	// EMPTY_USAGE on error/aborted calls: pi emits all-zero usage placeholders
	// on failed calls; match Track 1 (scion-bridge.js) by leaving token fields
	// nil and reporting not_reported rather than fabricating zeros.
	if isError && allPresentAreZero(in, out, cr, cw, reas) {
		in, out, cr, cw, reas = nil, nil, nil, nil, nil
	}

	// Guard against int64 overflow in context_input_total = input + cache_read + cache_write.
	ctxTotal, hasCtx, overflow := checkedSum3(in, cr, cw)
	if overflow {
		pu.overflowed = true
		pu.tokenStatus = telemetrycontract.TokenStatusMalformed
		pu.hasAnyData = true
		return pu
	}

	presentCount := 0
	for _, p := range []*int64{in, out, cr, cw, reas} {
		if p != nil {
			presentCount++
		}
	}

	pu.input = in
	pu.output = out
	pu.cacheRead = cr
	pu.cacheWrite = cw
	pu.reasoning = reas
	pu.costUSD = costUSD
	if hasCtx {
		pu.contextInput = &ctxTotal
	}
	pu.hasAnyData = presentCount > 0 || costUSD != nil

	switch presentCount {
	case 0:
		pu.tokenStatus = telemetrycontract.TokenStatusNotReported
	case 5:
		pu.tokenStatus = telemetrycontract.TokenStatusReported
	default:
		pu.tokenStatus = telemetrycontract.TokenStatusPartial
	}
	if forceUnverified {
		pu.tokenStatus = telemetrycontract.TokenStatusUnverified
	}
	return pu
}

func allPresentAreZero(ptrs ...*int64) bool {
	for _, p := range ptrs {
		if p != nil && *p != 0 {
			return false
		}
	}
	return true
}

func checkedSum3(a, b, c *int64) (int64, bool, bool) {
	if a == nil && b == nil && c == nil {
		return 0, false, false
	}
	var sum int64
	for _, p := range []*int64{a, b, c} {
		if p == nil {
			continue
		}
		if *p < 0 || sum > math.MaxInt64-*p {
			return 0, false, true
		}
		sum += *p
	}
	return sum, true, false
}

func maybeEmitMessageUsage(
	em *kit.Emitter,
	sess *kit.Session,
	entry *rawEntry,
	msg *rawMessage,
	lineIdx int,
	currentModel string,
	forceUnverified bool,
) error {
	role := strings.TrimSpace(string(msg.Role))
	stopReason := strings.TrimSpace(string(msg.StopReason))

	if role == "assistant" {
		// Skip non-terminal streaming placeholders (matches scion-bridge.js).
		if stopReason == "pending" || stopReason == "deferred" {
			return nil
		}
	}

	isError := stopReason == "error" || stopReason == "aborted" || strings.TrimSpace(string(msg.ErrorMessage)) != ""
	hasUsageObj := kit.HasNonNullJSON(msg.Usage)

	switch role {
	case "assistant":
		if !hasUsageObj && !isError {
			return nil
		}
	case "toolResult":
		// Fact sheet §3.4: scan toolResult lines too if they carry usage.
		if !hasUsageObj {
			return nil
		}
	default:
		if !hasUsageObj {
			return nil
		}
	}

	pu := decodeUsage(msg.Usage, isError, forceUnverified)
	if !pu.hasAnyData && !isError {
		return nil
	}

	ts := resolveEntryTimestamp(entry.Timestamp, msg.Timestamp)
	if ts == "" {
		sess.RecordParseError(fmt.Sprintf("line %d: usage record missing valid timestamp", lineIdx))
		return nil
	}

	rawModel := resolveProviderModel(string(msg.Provider), string(msg.Model), string(msg.ResponseModel))
	if rawModel == "" {
		rawModel = currentModel
	}
	model, modelSource := kit.ResolveModel(rawModel)
	if modelSource == telemetrycontract.ModelSourceEvent && sess.DefaultModel == "" {
		sess.DefaultModel = model
	}

	dedupeKey := buildPiDedupeKey(sess.SessionID, string(entry.ID), ts, model, lineIdx)
	status := telemetrycontract.UsageRecordStatusOK
	if isError {
		status = telemetrycontract.UsageRecordStatusError
	}

	rec := telemetrycontract.UsageRecordInput{
		SessionID:       sess.SessionID,
		DedupeKey:       dedupeKey,
		EventTS:         ts,
		Model:           model,
		ModelSource:     modelSource,
		Status:          status,
		Calls:           1,
		Input:           pu.input,
		Output:          pu.output,
		CacheRead:       pu.cacheRead,
		CacheWrite:      pu.cacheWrite,
		Reasoning:       pu.reasoning,
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     pu.tokenStatus,
	}
	if pu.costUSD != nil {
		kit.ApplyCostUSD(&rec, pu.costUSD)
	}
	return em.EmitUsage(rec)
}

func maybeEmitEntryUsage(
	em *kit.Emitter,
	sess *kit.Session,
	entry *rawEntry,
	lineIdx int,
	currentModel string,
	forceUnverified bool,
) error {
	if !kit.HasNonNullJSON(entry.Usage) {
		return nil
	}
	pu := decodeUsage(entry.Usage, false, forceUnverified)
	if !pu.hasAnyData {
		return nil
	}

	ts := parsePiTimestamp(entry.Timestamp)
	if ts == "" {
		sess.RecordParseError(fmt.Sprintf("line %d: %s usage record missing valid timestamp", lineIdx, strings.TrimSpace(string(entry.Type))))
		return nil
	}

	rawModel := resolveProviderModel(string(entry.Provider), kit.FirstNonEmpty(string(entry.Model), string(entry.ModelID)), string(entry.ResponseModel))
	if rawModel == "" {
		rawModel = currentModel
	}
	model, modelSource := kit.ResolveModel(rawModel)
	if modelSource == telemetrycontract.ModelSourceEvent && sess.DefaultModel == "" {
		sess.DefaultModel = model
	}

	dedupeKey := buildPiDedupeKey(sess.SessionID, string(entry.ID), ts, model, lineIdx)
	rec := telemetrycontract.UsageRecordInput{
		SessionID:       sess.SessionID,
		DedupeKey:       dedupeKey,
		EventTS:         ts,
		Model:           model,
		ModelSource:     modelSource,
		Status:          telemetrycontract.UsageRecordStatusOK,
		Calls:           1,
		Input:           pu.input,
		Output:          pu.output,
		CacheRead:       pu.cacheRead,
		CacheWrite:      pu.cacheWrite,
		Reasoning:       pu.reasoning,
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     pu.tokenStatus,
	}
	if pu.costUSD != nil {
		kit.ApplyCostUSD(&rec, pu.costUSD)
	}
	return em.EmitUsage(rec)
}

// --- ATIF step building ---

type atifStreamState struct {
	em              *kit.Emitter
	sess            *kit.Session
	forceUnverified bool
	currentModel    string
	pendingStep     *atifv18.Step
	pendingCallIDs  map[string]struct{}
	seenEntryIDs    *kit.BoundedSet
}

func (s *atifStreamState) flushPending() error {
	if s.pendingStep == nil {
		return nil
	}
	step := s.pendingStep
	s.pendingStep = nil
	s.pendingCallIDs = nil
	return s.em.EmitStep(s.sess.SessionID, step)
}

func (s *atifStreamState) processEntry(entry *rawEntry, lineIdx int) error {
	entryType := strings.TrimSpace(string(entry.Type))
	if entryType == "model_change" {
		if m := resolveProviderModel(string(entry.Provider), string(entry.ModelID), ""); m != "" {
			s.currentModel = m
		}
		return nil
	}
	// Deduplicate replayed ATIF entries across multi-generation files of the
	// same session using entry.id (model_change still updates currentModel above).
	if s.seenEntryIDs != nil {
		if entryID := kit.CapIdentifier(strings.TrimSpace(string(entry.ID)), kit.DefaultMaxIdentifierBytes); entryID != "" {
			if s.seenEntryIDs.Has(entryID) {
				return nil
			}
			s.seenEntryIDs.Add(entryID)
		}
	}
	switch entryType {

	case "message":
		var msg rawMessage
		if !kit.DecodeJSONObjectIfObject(entry.Message, &msg) {
			return nil
		}
		return s.processMessage(entry, &msg, lineIdx)

	case "compaction", "branch_summary":
		if err := s.flushPending(); err != nil {
			return err
		}
		summary := strings.TrimSpace(string(entry.Summary))
		if summary == "" {
			summary = "[" + entryType + "]"
		}
		ts := parsePiTimestamp(entry.Timestamp)
		hasUsage := kit.HasNonNullJSON(entry.Usage)
		var metrics *atifv18.Metrics
		var modelName *string
		source := "system"
		if hasUsage {
			pu := decodeUsage(entry.Usage, false, s.forceUnverified)
			if pu.hasAnyData {
				rawModel := resolveProviderModel(string(entry.Provider), kit.FirstNonEmpty(string(entry.Model), string(entry.ModelID)), string(entry.ResponseModel))
				if rawModel == "" {
					rawModel = s.currentModel
				}
				model, modelSource := kit.ResolveModel(rawModel)
				dedupeKey := ""
				if ts != "" {
					dedupeKey = buildPiDedupeKey(s.sess.SessionID, string(entry.ID), ts, model, lineIdx)
				}
				metrics = buildStepMetrics(pu, dedupeKey)
				if modelSource == telemetrycontract.ModelSourceEvent {
					modelName = kit.OptStrPtr(model)
				}
				// ATIF-v1.8 allows metrics/model_name only on source="agent".
				source = "agent"
			}
		}
		step := &atifv18.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Timestamp: kit.OptStrPtr(ts),
			Source:    source,
			ModelName: modelName,
			Message:   atifv18.TextMessage(summary),
			Metrics:   metrics,
		}
		return s.em.EmitStep(s.sess.SessionID, step)

	case "custom_message":
		if err := s.flushPending(); err != nil {
			return err
		}
		text, _, _ := extractContent(entry.Content)
		if text == "" {
			return nil
		}
		ts := parsePiTimestamp(entry.Timestamp)
		step := &atifv18.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Timestamp: kit.OptStrPtr(ts),
			Source:    "system",
			Message:   atifv18.TextMessage(text),
		}
		return s.em.EmitStep(s.sess.SessionID, step)
	}
	return nil
}

func (s *atifStreamState) processMessage(entry *rawEntry, msg *rawMessage, lineIdx int) error {
	role := strings.TrimSpace(string(msg.Role))
	ts := resolveEntryTimestamp(entry.Timestamp, msg.Timestamp)

	switch role {
	case "user":
		if err := s.flushPending(); err != nil {
			return err
		}
		text, _, _ := extractContent(msg.Content)
		step := &atifv18.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Timestamp: kit.OptStrPtr(ts),
			Source:    "user",
			Message:   atifv18.TextMessage(text),
		}
		return s.em.EmitStep(s.sess.SessionID, step)

	case "system", "developer":
		if err := s.flushPending(); err != nil {
			return err
		}
		text, _, _ := extractContent(msg.Content)
		if text == "" {
			return nil
		}
		step := &atifv18.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Timestamp: kit.OptStrPtr(ts),
			Source:    "system",
			Message:   atifv18.TextMessage(text),
		}
		return s.em.EmitStep(s.sess.SessionID, step)

	case "assistant":
		stopReason := strings.TrimSpace(string(msg.StopReason))
		if stopReason == "pending" || stopReason == "deferred" {
			return nil
		}
		if err := s.flushPending(); err != nil {
			return err
		}

		isError := stopReason == "error" || stopReason == "aborted" || strings.TrimSpace(string(msg.ErrorMessage)) != ""
		text, thinking, toolCalls := extractContent(msg.Content)
		if text == "" && isError && len(toolCalls) == 0 {
			errMsg := strings.TrimSpace(string(msg.ErrorMessage))
			if errMsg != "" {
				text = "[error] " + errMsg
			} else if stopReason != "" {
				text = "[" + stopReason + "]"
			}
		}

		rawModel := resolveProviderModel(string(msg.Provider), string(msg.Model), string(msg.ResponseModel))
		if rawModel == "" {
			rawModel = s.currentModel
		}
		model, modelSource := kit.ResolveModel(rawModel)
		var modelPtr *string
		if modelSource == telemetrycontract.ModelSourceEvent {
			modelPtr = kit.OptStrPtr(model)
		}

		var metrics *atifv18.Metrics
		if kit.HasNonNullJSON(msg.Usage) {
			pu := decodeUsage(msg.Usage, isError, s.forceUnverified)
			if pu.hasAnyData {
				dedupeKey := ""
				if ts != "" {
					dedupeKey = buildPiDedupeKey(s.sess.SessionID, string(entry.ID), ts, model, lineIdx)
				}
				metrics = buildStepMetrics(pu, dedupeKey)
			}
		}

		step := &atifv18.Step{
			StepID:           s.em.Sessions().NextStepID(s.sess.SessionID),
			Timestamp:        kit.OptStrPtr(ts),
			Source:           "agent",
			ModelName:        modelPtr,
			Message:          atifv18.TextMessage(text),
			ReasoningContent: kit.OptStrPtr(thinking),
			ToolCalls:        toolCalls,
			Metrics:          metrics,
		}

		if len(toolCalls) > 0 {
			s.pendingStep = step
			s.pendingCallIDs = make(map[string]struct{}, len(toolCalls))
			for _, tc := range toolCalls {
				s.pendingCallIDs[tc.ToolCallID] = struct{}{}
			}
			return nil
		}
		return s.em.EmitStep(s.sess.SessionID, step)

	case "toolResult":
		text, _, _ := extractContent(msg.Content)
		callID := kit.CapIdentifier(strings.TrimSpace(string(msg.ToolCallID)), kit.DefaultMaxIdentifierBytes)

		if s.pendingStep != nil {
			if s.pendingStep.Observation == nil {
				s.pendingStep.Observation = &atifv18.Observation{}
			}
			if len(s.pendingStep.Observation.Results) < maxPendingObservations {
				var srcCallID *string
				if callID != "" {
					if _, matched := s.pendingCallIDs[callID]; matched {
						srcCallID = &callID
					}
				}
				mc := atifv18.TextMessage(text)
				s.pendingStep.Observation.Results = append(s.pendingStep.Observation.Results, atifv18.ObservationResult{
					SourceCallID: srcCallID,
					Content:      &mc,
				})
				return nil
			}
			// Pending observation cap reached: flush and fall through.
			if err := s.flushPending(); err != nil {
				return err
			}
		}

		if text == "" {
			return nil
		}
		step := &atifv18.Step{
			StepID:    s.em.Sessions().NextStepID(s.sess.SessionID),
			Timestamp: kit.OptStrPtr(ts),
			Source:    "system",
			Message:   atifv18.TextMessage(text),
		}
		return s.em.EmitStep(s.sess.SessionID, step)
	}
	return nil
}

func buildStepMetrics(pu parsedUsage, dedupeKey string) *atifv18.Metrics {
	if !pu.hasAnyData || pu.overflowed {
		return nil
	}
	scionExtra := map[string]any{
		"input_derivation": telemetrycontract.InputDerivationReported,
		"token_status":     pu.tokenStatus,
	}
	if pu.input != nil {
		scionExtra["input"] = *pu.input
	}
	if pu.output != nil {
		scionExtra["output"] = *pu.output
	}
	if pu.cacheRead != nil {
		scionExtra["cache_read"] = *pu.cacheRead
	}
	if pu.cacheWrite != nil {
		scionExtra["cache_write"] = *pu.cacheWrite
	}
	if pu.reasoning != nil {
		scionExtra["reasoning"] = *pu.reasoning
	}
	if dedupeKey != "" {
		scionExtra["dedupe_key"] = dedupeKey
	}

	m := &atifv18.Metrics{
		PromptTokens:     pu.contextInput,
		CompletionTokens: pu.output,
		CachedTokens:     pu.cacheRead,
		CostUSD:          pu.costUSD,
		Extra: map[string]any{
			"scion": scionExtra,
		},
	}
	return m
}

// --- Content & helper utilities ---

func extractContent(raw json.RawMessage) (text string, thinking string, toolCalls []atifv18.ToolCall) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s, "", nil
		}
		return "", "", nil
	}

	var blocks []rawContentBlock
	if !kit.DecodeJSONArrayIfArray(trimmed, &blocks) {
		return "", "", nil
	}

	var textParts []string
	var thinkParts []string
	for idx, blk := range blocks {
		bType := strings.TrimSpace(string(blk.Type))
		switch bType {
		case "text":
			if s := string(blk.Text); s != "" {
				textParts = append(textParts, s)
			}
		case "thinking":
			t := string(blk.Thinking)
			if t == "" {
				t = string(blk.Text)
			}
			if t != "" {
				thinkParts = append(thinkParts, t)
			}
		case "image":
			textParts = append(textParts, "[image]")
		case "toolCall", "tool_use":
			if len(toolCalls) >= maxPendingToolCalls {
				continue
			}
			tcID := kit.CapIdentifier(strings.TrimSpace(string(blk.ID)), kit.DefaultMaxIdentifierBytes)
			if tcID == "" {
				tcID = fmt.Sprintf("call_%d", idx+1)
			}
			fnName := kit.CapIdentifier(strings.TrimSpace(string(blk.Name)), kit.DefaultMaxIdentifierBytes)
			if fnName == "" {
				fnName = "unknown"
			}
			argsRaw := blk.Arguments
			if !kit.HasNonNullJSON(argsRaw) {
				argsRaw = blk.Input
			}
			args := decodeToolArgs(argsRaw)
			toolCalls = append(toolCalls, atifv18.ToolCall{
				ToolCallID:   tcID,
				FunctionName: fnName,
				Arguments:    args,
			})
		}
	}

	return strings.Join(textParts, "\n"), strings.Join(thinkParts, "\n"), toolCalls
}

func decodeToolArgs(raw json.RawMessage) map[string]any {
	if !kit.HasNonNullJSON(raw) {
		return map[string]any{}
	}
	var obj map[string]any
	if kit.DecodeJSONObjectIfObject(raw, &obj) && obj != nil {
		return obj
	}
	// If arguments came as a JSON string, attempt to decode or wrap as raw.
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			var parsed map[string]any
			if json.Unmarshal([]byte(s), &parsed) == nil && parsed != nil {
				return parsed
			}
			return map[string]any{"raw": s}
		}
	}
	return map[string]any{}
}

func resolveProviderModel(provider, model, responseModel string) string {
	rawModel := strings.TrimSpace(responseModel)
	if rawModel == "" {
		rawModel = strings.TrimSpace(model)
	}
	provider = strings.TrimSpace(provider)
	if rawModel == "" {
		return ""
	}
	if provider != "" && !strings.HasPrefix(rawModel, provider+"/") {
		rawModel = provider + "/" + rawModel
	}
	return kit.CapIdentifier(rawModel, kit.DefaultMaxIdentifierBytes)
}

func resolveEntryTimestamp(entryTS, msgTS json.RawMessage) string {
	if ts := parsePiTimestamp(entryTS); ts != "" {
		return ts
	}
	return parsePiTimestamp(msgTS)
}

// parsePiTimestamp parses either an RFC3339 string or a positive finite Unix
// epoch timestamp (milliseconds when >= 1e11, seconds when >= 1). Never
// fabricates Unix epoch 0 or wall-clock time.
func parsePiTimestamp(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return ""
		}
		return kit.NormalizeTimestampStrict(s)
	}
	if trimmed[0] < '0' || trimmed[0] > '9' {
		return ""
	}
	var v float64
	if json.Unmarshal(trimmed, &v) != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return ""
	}
	var t time.Time
	if v >= 1e11 {
		// Epoch milliseconds (e.g. 1795719212534).
		if v > 253402300799999 {
			return ""
		}
		ms := int64(v)
		t = time.Unix(ms/1000, (ms%1000)*int64(time.Millisecond)).UTC()
	} else if v >= 1 {
		// Epoch seconds.
		if v > 253402300799 {
			return ""
		}
		sec := int64(v)
		nsec := int64(math.Round((v - float64(sec)) * 1e9))
		t = time.Unix(sec, nsec).UTC()
	} else {
		return ""
	}
	if t.Year() < 1 || t.Year() > 9999 {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

func buildPiDedupeKey(sessionID, rawEntryID, eventTS, model string, lineIdx int) string {
	entryID := kit.CapIdentifier(strings.TrimSpace(rawEntryID), kit.DefaultMaxIdentifierBytes)
	if entryID != "" {
		return kit.BuildDedupeKey(HarnessName, entryID, eventTS, model)
	}
	return kit.BuildDedupeKey(HarnessName, "pos", sessionID, strconv.Itoa(lineIdx))
}

func deriveSessionIDFromPath(relPath string) string {
	base := path.Base(relPath)
	base = strings.TrimSuffix(base, ".jsonl")
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == "/" {
		return kit.DefaultUnknownSessionID
	}
	return kit.CapIdentifier(base, kit.DefaultMaxIdentifierBytes)
}

// readLine reads one newline-delimited line from br with a hard byte cap.
// Returns (line, partialWithoutNewline, exceededCap, err).
func readLine(br *bufio.Reader, maxBytes int) ([]byte, bool, bool, error) {
	var buf []byte
	exceeded := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !exceeded {
			if len(buf)+len(chunk) > maxBytes {
				exceeded = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			return buf, len(buf) > 0, exceeded, io.EOF
		}
		if err != nil {
			return buf, false, exceeded, err
		}
		return buf, false, exceeded, nil
	}
}

// lineBitset stores 1 bit per 1-based line number for compact active-branch
// membership (1 million lines = 128 KiB).
type lineBitset struct {
	words []uint64
}

func newLineBitset(maxLine int) *lineBitset {
	n := (maxLine + 64) / 64
	return &lineBitset{words: make([]uint64, n)}
}

func (b *lineBitset) set(idx int) {
	if idx < 0 {
		return
	}
	w := idx / 64
	if w >= len(b.words) {
		return
	}
	b.words[w] |= 1 << (uint(idx) % 64)
}

func (b *lineBitset) has(idx int) bool {
	if b == nil || idx < 0 {
		return false
	}
	w := idx / 64
	if w >= len(b.words) {
		return false
	}
	return (b.words[w] & (1 << (uint(idx) % 64))) != 0
}
