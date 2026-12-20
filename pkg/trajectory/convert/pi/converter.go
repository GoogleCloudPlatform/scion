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
	"errors"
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
	// buffered in RAM to run two-pass active-branch resolution. Streams larger
	// than this threshold without io.Seeker cannot resolve the active parentId
	// path without buffering unboundedly, so they emit Tier A usage_records
	// only and record a counted parse error rather than emitting abandoned
	// branches into ATIF. Seekable inputs always use the two-pass path at any
	// size with zero body buffering.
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

	// maxTreeNodes caps the number of id-bearing entries indexed when resolving
	// a branched session's active parentId path (~35–50 MiB temporary peak,
	// well within convjob's 768 MiB GOMEMLIMIT / 2 GiB RLIMIT_AS). Branched
	// files exceeding this cap emit all Tier A usage_records and record a
	// counted parse error rather than emitting partial/unfiltered ATIF or OOMing.
	maxTreeNodes = 500_000

	// maxReplayIDs caps the total number of 16-byte entry ID hashes tracked
	// across distinct files sharing one session_id (~35 MiB max). Sessions
	// exceeding this cap record a counted parse error and stop emitting
	// cross-file ATIF steps rather than growing memory with request-free entries.
	maxReplayIDs = 500_000
)

var (
	errTreeNodeCapExceeded = errors.New("pi converter: branched tree node cap exceeded")
	errReplayCapExceeded   = errors.New("pi converter: cross-file ATIF replay dedupe cap exceeded")
)

// testedPiVersionPatterns lists the pi version globs validated against this
// parser version (pinned PI_VERSION=1.3.0 in harnesses/pi/Dockerfile).
var testedPiVersionPatterns = []string{"1.3.*"}

var defaultSessionStatKeys = []string{
	"lines_read",
	"partial_trailing_lines",
	"abandoned_branch_entries_skipped",
	"superseded_generations",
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

// ATIFSchemaVersion implements convert.Converter.
func (*Converter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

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
	Content       json.RawMessage  `json:"content"`
	Message       json.RawMessage  `json:"message"`
	Usage         json.RawMessage  `json:"usage"`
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
	IsError       json.RawMessage `json:"isError"`
	Usage         json.RawMessage `json:"usage"`
}

type rawUsage struct {
	Input      kit.FlexInt64Ptr `json:"input"`
	Output     kit.FlexInt64Ptr `json:"output"`
	CacheRead  kit.FlexInt64Ptr `json:"cacheRead"`
	CacheWrite kit.FlexInt64Ptr `json:"cacheWrite"`
	Reasoning  kit.FlexInt64Ptr `json:"reasoning"`
	Cost       json.RawMessage  `json:"cost"`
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

type usageEmitter interface {
	Sessions() *kit.SessionTracker
	EmitUsage(telemetrycontract.UsageRecordInput) error
}

type pass2Runner func(
	ctx context.Context,
	relPath string,
	r io.Reader,
	sess *kit.Session,
	active *lineBitset,
	forceUnverified bool,
	replay *replayIDTracker,
	fileSeq int32,
) error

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

	pass2 := func(ctx context.Context, relPath string, r io.Reader, sess *kit.Session, active *lineBitset, forceUnverified bool, replay *replayIDTracker, fileSeq int32) error {
		return runPass2ATIF(ctx, relPath, r, em, sess, active, forceUnverified, replay, fileSeq)
	}
	if err := runConvertFiles(ctx, in.Files, sessions, em, forceUnverified, pass2); err != nil {
		return err
	}

	return em.EmitAllSessionMeta(explicitVer, defaultSessionStatKeys)
}

func runConvertFiles(
	ctx context.Context,
	inFiles []convert.File,
	sessions *kit.SessionTracker,
	em usageEmitter,
	forceUnverified bool,
	pass2 pass2Runner,
) error {
	files := kit.SortFiles(inFiles)

	// Pre-scan only the first line of each file to count how many distinct
	// NativeRelativePaths map to each normalized session_id. Single-path
	// sessions never need cross-path replay tracking and therefore never
	// consume the shared maxReplayIDs budget.
	pathsBySess := make(map[string]map[string]struct{})
	if len(files) > 1 {
		for i := range files {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			if files[i].Reader == nil {
				continue
			}
			rawSID, err := peekFileSessionID(ctx, &files[i])
			if err != nil {
				return err
			}
			normSID := sessions.NormalizeID(rawSID)
			pset, ok := pathsBySess[normSID]
			if !ok {
				pset = make(map[string]struct{})
				pathsBySess[normSID] = pset
			}
			pset[files[i].NativeRelativePath] = struct{}{}
		}
	}

	// Cross-file ATIF replay dedupe tracker, bounded run-wide at maxReplayIDs.
	// Only sessions that span >= 2 distinct NativeRelativePaths (or >= 2
	// non-superseded generations of one path) consult this tracker.
	var replay *replayIDTracker
	if len(files) > 1 {
		replay = &replayIDTracker{
			maxTotal: maxReplayIDs,
			bySess:   make(map[string]map[[16]byte]int32),
		}
	}

	// Process one NativeRelativePath group at a time in deterministic
	// (NativeRelativePath, Generation) order so non-seekable buffers (up to
	// 4 MiB each) are freed immediately once their path group completes rather
	// than accumulating across all files in the run.
	fileSeq := int32(0)
	for i := 0; i < len(files); {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		relPath := files[i].NativeRelativePath
		j := i + 1
		for j < len(files) && files[j].NativeRelativePath == relPath {
			j++
		}
		if err := convertPathGroup(ctx, files[i:j], em, forceUnverified, replay, pathsBySess, &fileSeq, pass2); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// peekFileSessionID inspects the first non-blank line of f using the exact
// same rules as Pass 1 (unlimited leading blank lines and maxLineReadBytes for
// seekable readers; bounded by maxNonSeekableBufferBytes for non-seekable
// readers, which are usage-only beyond that size) to extract its session
// header id, falling back to deriveSessionIDFromPath. Seekable readers are
// rewound to their original offset; non-seekable readers retain up to
// maxNonSeekableBufferBytes+1 (4 MiB) of peeked prefix per file via
// io.MultiReader until that path group is processed (production inputs are
// seekable via OpenSpooledFile).
func peekFileSessionID(ctx context.Context, f *convert.File) (string, error) {
	fallback := deriveSessionIDFromPath(f.NativeRelativePath)

	if rs, ok := f.Reader.(io.ReadSeeker); ok {
		startPos, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return "", fmt.Errorf("pi converter: seek %s (header peek): %w", f.NativeRelativePath, err)
		}
		sid, readErr := readHeaderSessionID(ctx, rs, fallback, maxLineReadBytes)
		if _, err := rs.Seek(startPos, io.SeekStart); err != nil {
			return "", fmt.Errorf("pi converter: rewind %s (header peek): %w", f.NativeRelativePath, err)
		}
		if readErr != nil {
			return "", fmt.Errorf("pi converter: read %s (header peek): %w", f.NativeRelativePath, readErr)
		}
		return sid, nil
	}

	var buf bytes.Buffer
	tee := io.TeeReader(io.LimitReader(f.Reader, maxNonSeekableBufferBytes+1), &buf)
	sid, readErr := readHeaderSessionID(ctx, tee, fallback, maxNonSeekableBufferBytes)
	f.Reader = io.MultiReader(bytes.NewReader(buf.Bytes()), f.Reader)
	if readErr != nil {
		return "", fmt.Errorf("pi converter: read %s (header peek): %w", f.NativeRelativePath, readErr)
	}
	return sid, nil
}

func readHeaderSessionID(ctx context.Context, r io.Reader, fallback string, maxLineBytes int) (string, error) {
	br := bufio.NewReaderSize(r, 4096)
	for {
		if ctx != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		line, _, tooLong, err := readLine(br, maxLineBytes)
		if err == io.EOF && len(line) == 0 {
			return fallback, nil
		}
		if err != nil && err != io.EOF {
			return "", err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err == io.EOF {
				return fallback, nil
			}
			continue
		}
		if tooLong {
			return fallback, nil
		}
		var hdr struct {
			Type kit.FlexString `json:"type"`
			ID   kit.FlexString `json:"id"`
		}
		if json.Unmarshal(trimmed, &hdr) == nil &&
			strings.TrimSpace(string(hdr.Type)) == "session" {
			if id := kit.CapIdentifier(strings.TrimSpace(string(hdr.ID)), kit.DefaultMaxIdentifierBytes); id != "" {
				return id, nil
			}
		}
		return fallback, nil
	}
}

type genCandidate struct {
	relPath   string
	rs        io.ReadSeeker
	startPos  int64
	p1        pass1Result
	usageOnly bool
}

// convertPathGroup processes all generations of a single NativeRelativePath:
//   - Pass 1 scans every generation to emit all Tier A usage_records.
//   - An older generation is superseded for ATIF ONLY when the newest
//     generation is ATIF-eligible, has the exact same session_id, and has at
//     least as many bytes (bytesRead >= older.bytesRead). Superseded
//     generations are counted in session_meta.stats.superseded_generations.
//   - Otherwise (truncated-and-regrown smaller file, or different session_id),
//     both generations emit ATIF under the bounded replay dedupe tracker so
//     legitimate steps are never silently dropped.
func convertPathGroup(
	ctx context.Context,
	group []convert.File,
	em usageEmitter,
	forceUnverified bool,
	replay *replayIDTracker,
	pathsBySess map[string]map[string]struct{},
	fileSeq *int32,
	pass2 pass2Runner,
) error {
	cands := make([]genCandidate, 0, len(group))
	for _, f := range group {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if f.Reader == nil {
			continue
		}
		rs, startPos, usageOnly, err := prepareSeekableForFile(ctx, f, em, forceUnverified)
		if err != nil {
			return err
		}
		if usageOnly {
			cands = append(cands, genCandidate{relPath: f.NativeRelativePath, usageOnly: true})
			continue
		}
		p1, err := runPass1UsageAndDetectBranch(ctx, f.NativeRelativePath, rs, em, forceUnverified)
		if err != nil {
			return err
		}
		if p1.sess == nil {
			continue
		}
		cands = append(cands, genCandidate{
			relPath:  f.NativeRelativePath,
			rs:       rs,
			startPos: startPos,
			p1:       p1,
		})
	}
	if len(cands) == 0 {
		return nil
	}

	newest := cands[len(cands)-1]
	// Determine which candidates will emit ATIF (non-superseded) and count how
	// many non-superseded generations in this group share each session_id.
	superseded := make([]bool, len(cands))
	nonSupersededBySess := make(map[string]int, len(cands))
	for idx, c := range cands {
		if c.usageOnly {
			continue
		}
		if idx < len(cands)-1 &&
			!newest.usageOnly &&
			newest.p1.sess != nil &&
			c.p1.sess.SessionID == newest.p1.sess.SessionID &&
			newest.p1.bytesRead >= c.p1.bytesRead {
			superseded[idx] = true
			c.p1.sess.AddStat("superseded_generations", 1)
			continue
		}
		nonSupersededBySess[c.p1.sess.SessionID]++
	}

	for idx, c := range cands {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if c.usageOnly || superseded[idx] {
			continue
		}

		var active *lineBitset
		if c.p1.hasBranch {
			if _, err := c.rs.Seek(c.startPos, io.SeekStart); err != nil {
				return fmt.Errorf("pi converter: rewind %s for tree pass: %w", c.relPath, err)
			}
			var err error
			active, err = buildActiveLineBitset(ctx, c.rs, c.p1.totalLines, maxTreeNodes)
			if errors.Is(err, errTreeNodeCapExceeded) {
				c.p1.sess.RecordParseError(fmt.Sprintf("branched session exceeds %d tree node cap; ATIF skipped to stay within memory budget", maxTreeNodes))
				continue
			}
			if err != nil {
				return err
			}
		}

		if _, err := c.rs.Seek(c.startPos, io.SeekStart); err != nil {
			return fmt.Errorf("pi converter: rewind %s for ATIF pass: %w", c.relPath, err)
		}
		*fileSeq++
		var sessReplay *replayIDTracker
		if len(pathsBySess[c.p1.sess.SessionID]) > 1 || nonSupersededBySess[c.p1.sess.SessionID] > 1 {
			sessReplay = replay
		}
		err := pass2(ctx, c.relPath, c.rs, c.p1.sess, active, forceUnverified, sessReplay, *fileSeq)
		if errors.Is(err, errReplayCapExceeded) {
			c.p1.sess.RecordParseError(fmt.Sprintf("cross-file ATIF replay dedupe exceeds %d entry cap; remaining ATIF skipped to stay within memory budget", maxReplayIDs))
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func prepareSeekableForFile(ctx context.Context, f convert.File, em usageEmitter, forceUnverified bool) (io.ReadSeeker, int64, bool, error) {
	if rs, ok := f.Reader.(io.ReadSeeker); ok {
		startPos, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, 0, false, fmt.Errorf("pi converter: seek %s: %w", f.NativeRelativePath, err)
		}
		return rs, startPos, false, nil
	}

	// Non-seekable io.Reader: buffer up to maxNonSeekableBufferBytes. If EOF is
	// reached within the budget, run the exact two-pass active-branch path and
	// release the buffer as soon as this path group finishes. Otherwise emit
	// Tier A usage_records in streaming mode and record a counted parse error
	// rather than emitting unverified/abandoned ATIF steps.
	lr := io.LimitReader(f.Reader, maxNonSeekableBufferBytes+1)
	prefix, err := io.ReadAll(lr)
	if err != nil {
		return nil, 0, false, fmt.Errorf("pi converter: read %s: %w", f.NativeRelativePath, err)
	}
	if int64(len(prefix)) <= maxNonSeekableBufferBytes {
		return bytes.NewReader(prefix), 0, false, nil
	}

	combined := io.MultiReader(bytes.NewReader(prefix), f.Reader)
	if err := convertNonSeekableUsageOnly(ctx, f.NativeRelativePath, combined, em, forceUnverified); err != nil {
		return nil, 0, true, err
	}
	return nil, 0, true, nil
}

// convertNonSeekableUsageOnly handles non-seekable streams larger than
// maxNonSeekableBufferBytes: it scans all lines to emit accurate Tier A
// usage_records and records a counted parse error rather than emitting
// potentially abandoned branches into ATIF.
func convertNonSeekableUsageOnly(ctx context.Context, relPath string, r io.Reader, em usageEmitter, forceUnverified bool) error {
	p1, err := runPass1UsageAndDetectBranch(ctx, relPath, r, em, forceUnverified)
	if err != nil {
		return err
	}
	if p1.sess == nil {
		p1.sess = em.Sessions().Ensure(deriveSessionIDFromPath(relPath), relPath, false, "", "")
	}
	p1.sess.RecordParseError(fmt.Sprintf("non-seekable input exceeds %d byte buffer; ATIF skipped to avoid emitting abandoned branches", maxNonSeekableBufferBytes))
	return nil
}

type pass1Result struct {
	sess       *kit.Session
	hasBranch  bool
	totalLines int
	bytesRead  int64
}

func runPass1UsageAndDetectBranch(
	ctx context.Context,
	relPath string,
	r io.Reader,
	em usageEmitter,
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
		res.bytesRead += int64(len(line))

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

// treeNode stores compact per-entry tree linkage (8 bytes per id-bearing entry)
// so blank/malformed lines consume zero tree memory.
type treeNode struct {
	lineIdx    int32
	parentNode int32
}

// buildActiveLineBitset performs a lightweight tree-edge scan over a branched
// session file, indexing only id-bearing entries via compact [16]byte ID hashes
// and 8-byte treeNode records (no message bodies, zero allocation for blank or
// malformed lines), bounded by nodeCap. When the file exceeds nodeCap, it
// returns errTreeNodeCapExceeded so the caller degrades cleanly to usage-only.
func buildActiveLineBitset(ctx context.Context, r io.Reader, totalLines, nodeCap int) (*lineBitset, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	initCap := min(totalLines, 1024)
	if nodeCap > 0 && initCap > nodeCap {
		initCap = nodeCap
	}
	idToNode := make(map[[16]byte]int32, initCap)
	nodes := make([]treeNode, 0, initCap)

	var (
		lineIdx    int
		activeLeaf int32 = -1
		maxLine    int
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
		if nodeCap > 0 && len(nodes) >= nodeCap {
			return nil, errTreeNodeCapExceeded
		}
		var parentNode int32 = -1
		if parentID != "" {
			if pNode, ok := idToNode[kit.HashKey16(parentID)]; ok {
				parentNode = pNode
			}
		}
		nodeIdx := int32(len(nodes))
		nodes = append(nodes, treeNode{
			lineIdx:    int32(lineIdx),
			parentNode: parentNode,
		})
		idToNode[kit.HashKey16(entryID)] = nodeIdx
		activeLeaf = nodeIdx
		maxLine = lineIdx

		if err == io.EOF {
			break
		}
	}

	if activeLeaf < 0 {
		return nil, nil
	}

	bs := newLineBitset(maxLine + 1)
	visited := newLineBitset(len(nodes))
	cur := activeLeaf
	for cur >= 0 && int(cur) < len(nodes) {
		if visited.has(int(cur)) {
			// Cycle guard.
			break
		}
		visited.set(int(cur))
		bs.set(int(nodes[cur].lineIdx))
		cur = nodes[cur].parentNode
	}
	return bs, nil
}

// replayIDTracker tracks exact 16-byte entry ID hashes per session across
// distinct files sharing a session_id, bounded run-wide by maxTotal so
// request-free multi-file sessions cannot exhaust memory. Storing the first
// file sequence number ensures duplicate entry IDs within a single file behave
// identically in single-file and multi-file runs while cross-file duplicates
// are suppressed.
type replayIDTracker struct {
	maxTotal int
	total    int
	bySess   map[string]map[[16]byte]int32
}

// checkAndMark returns (duplicateFromEarlierFile, capExceeded).
func (r *replayIDTracker) checkAndMark(sid string, kh [16]byte, fileSeq int32) (bool, bool) {
	if r == nil {
		return false, false
	}
	s, ok := r.bySess[sid]
	if !ok {
		s = make(map[[16]byte]int32)
		r.bySess[sid] = s
	}
	if firstFile, seen := s[kh]; seen {
		return firstFile != fileSeq, false
	}
	if r.maxTotal > 0 && r.total >= r.maxTotal {
		return false, true
	}
	s[kh] = fileSeq
	r.total++
	return false, false
}

func runPass2ATIF(
	ctx context.Context,
	relPath string,
	r io.Reader,
	em *kit.Emitter,
	sess *kit.Session,
	active *lineBitset,
	forceUnverified bool,
	replay *replayIDTracker,
	fileSeq int32,
) error {
	br := bufio.NewReaderSize(r, 64*1024)
	state := &atifStreamState{
		em:              em,
		sess:            sess,
		forceUnverified: forceUnverified,
		replay:          replay,
		fileSeq:         fileSeq,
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
	em usageEmitter,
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

	// Match harnesses/pi/home/.pi/agent/extensions/scion-bridge.js: only
	// stopReason "error" or "aborted" marks a failed model call.
	isError := stopReason == "error" || stopReason == "aborted"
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
	em usageEmitter,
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
	replay          *replayIDTracker
	fileSeq         int32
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
	// Deduplicate replayed ATIF entries across distinct files sharing one
	// session_id using a bounded exact per-session set of 16-byte entry ID
	// hashes (model_change still updates currentModel above).
	if s.replay != nil {
		if entryID := kit.CapIdentifier(strings.TrimSpace(string(entry.ID)), kit.DefaultMaxIdentifierBytes); entryID != "" {
			dup, capHit := s.replay.checkAndMark(s.sess.SessionID, kit.HashKey16(entryID), s.fileSeq)
			if capHit {
				s.pendingStep = nil
				s.pendingCallIDs = nil
				return errReplayCapExceeded
			}
			if dup {
				return nil
			}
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

		// Match harnesses/pi/home/.pi/agent/extensions/scion-bridge.js: only
		// stopReason "error" or "aborted" marks a failed model call.
		isError := stopReason == "error" || stopReason == "aborted"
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

// buildPiDedupeKey returns an injective dedupe_key:
//   - normal (3 escaped components): pi:<entry.id>:<event_ts>:<model>
//   - fallback (4 escaped components): pi:pos:v1:<session_id>:<line_ordinal>
//
// Because kit.BuildDedupeKey escapes ':' as '%3A', the 3-component normal form
// and 4-component positional fallback form have disjoint unescaped-colon counts
// and can never collide even on crafted inputs.
func buildPiDedupeKey(sessionID, rawEntryID, eventTS, model string, lineIdx int) string {
	entryID := kit.CapIdentifier(strings.TrimSpace(rawEntryID), kit.DefaultMaxIdentifierBytes)
	if entryID != "" {
		return kit.BuildDedupeKey(HarnessName, entryID, eventTS, model)
	}
	return kit.BuildDedupeKey(HarnessName, "pos", "v1", sessionID, strconv.Itoa(lineIdx))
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
