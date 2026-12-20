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

// Package antigravity implements the whole-run, streaming, deterministic
// Track 2 L1 Go trajectory converter for the Antigravity (agy) CLI harness.
//
// Dual native sources:
//   - Usage records come from the in-repo SQLite protobuf decoder
//     pkg/trajectory/agydecode over .gemini/antigravity-cli/conversations/*.db
//     snapshots (both vacuum_into and raw_copy_tar), sharing one
//     agydecode.DedupeState across all DBs in the run so forked DBs never
//     double-count and selecting only the latest generation per .db path.
//   - ATIF-v1.8 steps come from streaming
//     .gemini/antigravity-cli/brain/<conv-id>/.system_generated/logs/transcript_full.jsonl
//     files, joined with decoded DB per-step usage when present.
//
// Isolation invariant (AC8): this package lives under pkg/trajectory/convert/
// and must never be imported by pkg/hub or pkg/runtimebroker.
package antigravity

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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/agydecode"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// HarnessName is the canonical Scion harness identifier for Antigravity.
	HarnessName = "antigravity"

	// ParserVersionName is the built-in converter parser_version for Antigravity.
	ParserVersionName = "antigravity-1"

	// maxTranscriptLineBytes bounds how many bytes of a single JSONL line are
	// buffered in memory before discarding the remainder and recording a parse
	// error. Generous enough for multi-hundred-KiB tool outputs while keeping
	// peak RSS strictly O(1) on adversarial megabyte-line inputs.
	maxTranscriptLineBytes = 4 << 20 // 4 MiB

	// maxPendingSnapshots bounds the in-flight non-terminal (RUNNING) snapshot
	// window per transcript file by entry count.
	maxPendingSnapshots = 64

	// maxPendingTranscriptBytes bounds total live bytes buffered across
	// in-flight RUNNING snapshots and pending tool-call observations so a
	// hostile transcript with megabyte lines cannot inflate heap past a few
	// MiB (stays far below GOMEMLIMIT).
	maxPendingTranscriptBytes = 8 << 20 // 8 MiB

	// defaultMaxWorkDirBytes bounds cumulative snapshot bytes materialized
	// into WorkDir across all DB artifacts in a single run (2 GiB).
	defaultMaxWorkDirBytes int64 = telemetrycontract.DefaultTrajectoryMaxRunRawBytes

	// maxEmittedKeysPerSession bounds the per-session (step_index, type, source)
	// deduplication set across transcript generations.
	maxEmittedKeysPerSession = 16384

	// maxDBJoinEntriesPerSession bounds the number of DB step-usage entries
	// retained in memory for joining onto transcript PLANNER_RESPONSE steps.
	maxDBJoinEntriesPerSession = 8192

	// maxSharedDedupeRoots bounds the cross-DB agydecode.DedupeState when a
	// run has many conversation DBs so peak live heap stays within O(requests)
	// memory slope bounds while preserving full union-find bridging and growth
	// deltas for large (>4096-root) forks. Beyond this bound, kit.DedupeGuard
	// still enforces run-wide dedupe_key uniqueness in ~32 B/request.
	maxSharedDedupeRoots = 8192

	// maxObsResultsPerStep caps observation results attached to one pending
	// agent step before flushing so a burst cannot exceed the 1 MiB line cap.
	maxObsResultsPerStep = 64
)

func init() {
	convert.Register(New())
}

// Options configures optional converter limits (primarily for testing).
type Options struct {
	// MaxSnapshotBytes overrides defaultMaxSnapshotBytes (512 MiB).
	MaxSnapshotBytes int64
	// MaxWorkDirBytes overrides defaultMaxWorkDirBytes (2 GiB).
	MaxWorkDirBytes int64
}

// Converter implements convert.Converter for the Antigravity CLI harness.
type Converter struct {
	opts Options
}

// New returns a new Antigravity converter with default options.
func New() *Converter {
	return &Converter{}
}

// NewWithOptions returns an Antigravity converter with custom options.
func NewWithOptions(opts Options) *Converter {
	return &Converter{opts: opts}
}

// Harness returns "antigravity".
func (*Converter) Harness() string { return HarnessName }

// ParserVersion returns "antigravity-1".
func (*Converter) ParserVersion() string { return ParserVersionName }

// ATIFSchemaVersion implements convert.Converter.
func (*Converter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

// dbStepUsage holds the compact decoded DB usage summary joined onto a
// matching transcript PLANNER_RESPONSE step.
type dbStepUsage struct {
	input           *int64
	output          *int64
	cacheRead       *int64
	cacheWrite      *int64
	reasoning       *int64
	inputDerivation string
	tokenStatus     string
	dedupeKey       string
	model           string
}

type classifiedFile struct {
	file   convert.File
	isDB   bool
	convID string
}

type usageEmitter interface {
	Sessions() *kit.SessionTracker
	EmitUsage(telemetrycontract.UsageRecordInput) error
}

type transcriptProcessor func(
	ctx context.Context,
	sess *kit.Session,
	file convert.File,
	dbUsageByIdx map[int64][]dbStepUsage,
	emittedKeys *kit.BoundedSet,
) error

// Convert transforms a run's Antigravity SQLite conversation snapshots and
// brain transcript_full.jsonl files into canonical Track 2 L1 records.
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	em, err := kit.NewEmitter(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionName,
		AgentName:     HarnessName,
		WorkDir:       in.WorkDir,
	}, emit)
	if err != nil {
		return err
	}

	agentVersion, err := runConvert(ctx, in, em, c.opts, func(
		ctx context.Context,
		sess *kit.Session,
		file convert.File,
		dbUsageByIdx map[int64][]dbStepUsage,
		emittedKeys *kit.BoundedSet,
	) error {
		return c.processTranscriptFile(ctx, em, sess, file, dbUsageByIdx, emittedKeys)
	})
	if err != nil {
		return err
	}
	return em.EmitAllSessionMeta(agentVersion, nil)
}

func runConvert(
	ctx context.Context,
	in convert.Input,
	em usageEmitter,
	opts Options,
	processTranscript transcriptProcessor,
) (string, error) {
	sorted := kit.SortFiles(in.Files)

	// Classify files into DB snapshots vs JSONL transcripts. For each .db
	// NativeRelativePath, retain all generations so we can try newest-first and
	// select the latest VALID generation (falling back to an earlier generation
	// if the latest snapshot fails unpack or PRAGMA integrity_check while
	// counting the corrupt generation as a parse error).
	type dbPathGroup struct {
		relPath string
		convID  string
		gens    []convert.File
	}
	var (
		dbGroupIdx       = make(map[string]int) // relPath -> index in dbGroups
		dbGroups         []dbPathGroup
		transcripts      []classifiedFile
		unsupportedFiles []classifiedFile
		prefPathByID     = make(map[string]string) // convID -> preferred NativeRelativePath
		hasTranscript    = make(map[string]bool)
	)
	for _, f := range sorted {
		kind := strings.TrimSpace(f.Kind)
		switch {
		case kind == telemetrycontract.TrajectoryArtifactKindSnapshot || (kind == "" && isDBArtifact(f.NativeRelativePath)):
			convID := convIDFromDBPath(f.NativeRelativePath)
			if idx, exists := dbGroupIdx[f.NativeRelativePath]; exists {
				dbGroups[idx].gens = append(dbGroups[idx].gens, f)
			} else {
				dbGroupIdx[f.NativeRelativePath] = len(dbGroups)
				dbGroups = append(dbGroups, dbPathGroup{
					relPath: f.NativeRelativePath,
					convID:  convID,
					gens:    []convert.File{f},
				})
			}
			if _, ok := prefPathByID[convID]; !ok {
				prefPathByID[convID] = f.NativeRelativePath
			}
		case kind == telemetrycontract.TrajectoryArtifactKindJSONLAppend || kind == "":
			convID := convIDFromTranscriptPath(f.NativeRelativePath)
			transcripts = append(transcripts, classifiedFile{file: f, isDB: false, convID: convID})
			hasTranscript[convID] = true
			// Prefer the transcript path as session_meta.native_relative_path
			// when both DB and transcript exist for a conversation.
			if prev, ok := prefPathByID[convID]; !ok || isDBArtifact(prev) {
				prefPathByID[convID] = f.NativeRelativePath
			}
		default:
			convID := convIDFromTranscriptPath(f.NativeRelativePath)
			unsupportedFiles = append(unsupportedFiles, classifiedFile{file: f, isDB: false, convID: convID})
			if _, ok := prefPathByID[convID]; !ok {
				prefPathByID[convID] = f.NativeRelativePath
			}
		}
	}

	for _, cf := range unsupportedFiles {
		relPath := prefPathByID[cf.convID]
		sess := em.Sessions().Ensure(cf.convID, relPath, false, "", "")
		sess.RecordParseError(fmt.Sprintf("unsupported artifact kind %q for %s", cf.file.Kind, path.Base(cf.file.NativeRelativePath)))
	}

	// Use Input.HarnessVersion directly; do not infer a harness version from
	// transcript JSON fields. When absent, agydecode emits StatusUnverified
	// (token_status="unverified") while still deduplicating across forked DBs
	// via DedupeUnverified.
	resolvedVersion := strings.TrimSpace(in.HarnessVersion)

	remainingWorkDirBytes := opts.MaxWorkDirBytes
	if remainingWorkDirBytes <= 0 {
		remainingWorkDirBytes = defaultMaxWorkDirBytes
	}

	// Phase 1: Decode all SQLite DBs in deterministic sorted order with ONE
	// shared agydecode.DedupeState across all DBs in the run (forked-DB
	// deduplication, union-find bridging, and growth-delta max-merge,
	// ptone/scion#9563). When a run has only one DB path, DecodeFile's internal
	// per-file DedupeState is sufficient without retaining DedupeState maps
	// across files.
	var sharedDedupe *agydecode.DedupeState
	if len(dbGroups) > 1 {
		sharedDedupe = agydecode.NewDedupeState()
	}
	dbUsageBySession := make(map[string]map[int64][]dbStepUsage)

	for _, grp := range dbGroups {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		relPath := prefPathByID[grp.convID]
		sess := em.Sessions().Ensure(grp.convID, relPath, false, "", "")
		var joinMap map[string]map[int64][]dbStepUsage
		if hasTranscript[grp.convID] {
			joinMap = dbUsageBySession
		}
		// Try generations from highest (latest) to lowest until one passes
		// unpack and PRAGMA integrity_check. Sort explicitly descending by
		// Generation so newest-first order holds regardless of whether
		// kit.SortFiles received Kind=="snapshot" (descending) or Kind==""
		// (ascending). Each corrupt/invalid generation records a counted parse
		// error; older valid generations are never silently discarded by a torn
		// latest snapshot.
		sort.SliceStable(grp.gens, func(i, j int) bool {
			return grp.gens[i].Generation > grp.gens[j].Generation
		})
		for _, genFile := range grp.gens {
			decoded, err := processDBFile(ctx, em, sess, genFile, resolvedVersion, in.WorkDir, opts.MaxSnapshotBytes, &remainingWorkDirBytes, sharedDedupe, joinMap)
			if err != nil {
				return "", err
			}
			if decoded || strings.TrimSpace(in.WorkDir) == "" {
				break
			}
		}
		if sharedDedupe != nil && len(sharedDedupe.Emitted) > maxSharedDedupeRoots {
			sharedDedupe.Prune(maxSharedDedupeRoots)
		}
	}
	sharedDedupe = nil

	// Phase 2: Stream all transcript_full.jsonl files in deterministic sorted
	// (NativeRelativePath, Generation) order, emitting ATIF steps and
	// joining DB metrics when present.
	emittedKeysBySess := make(map[string]*kit.BoundedSet)
	for i, cf := range transcripts {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		relPath := prefPathByID[cf.convID]
		sess := em.Sessions().Ensure(cf.convID, relPath, false, "", "")
		emittedKeys := emittedKeysBySess[sess.SessionID]
		if emittedKeys == nil {
			emittedKeys = kit.NewBoundedSet(maxEmittedKeysPerSession)
			emittedKeysBySess[sess.SessionID] = emittedKeys
		}
		if err := processTranscript(ctx, sess, cf.file, dbUsageBySession[sess.SessionID], emittedKeys); err != nil {
			return "", err
		}
		// Release per-session DB join map once all transcripts for this convID
		// have been processed (sorted order groups identical relPaths together).
		if i+1 >= len(transcripts) || transcripts[i+1].convID != cf.convID {
			delete(dbUsageBySession, sess.SessionID)
		}
	}

	// Phase 3: Return resolved agent version for session_meta emission.
	agentVersion := agydecode.NormalizeVersion(resolvedVersion)
	if agentVersion == "" && resolvedVersion != "" {
		agentVersion = kit.CapIdentifier(resolvedVersion, kit.DefaultMaxIdentifierBytes)
	}
	return agentVersion, nil
}

func processDBFile(
	ctx context.Context,
	em usageEmitter,
	sess *kit.Session,
	file convert.File,
	harnessVersion string,
	workDir string,
	maxSnapshotBytes int64,
	remainingWorkDirBytes *int64,
	sharedDedupe *agydecode.DedupeState,
	dbUsageBySession map[string]map[int64][]dbStepUsage,
) (bool, error) {
	stableName := path.Base(file.NativeRelativePath)
	if file.Reader == nil {
		sess.RecordParseError(fmt.Sprintf("db %s: nil reader", stableName))
		return false, nil
	}

	// Materialize snapshot (vacuum_into or raw_copy_tar) into a private 0700
	// subdirectory of workDir and run PRAGMA integrity_check before decoding.
	// If workDir is empty, materializeSnapshot fails without writing outside it.
	snap, err := materializeSnapshot(ctx, file.Reader, file.SnapshotMethod, file.Size, sess.SessionID, workDir, maxSnapshotBytes, remainingWorkDirBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		sess.RecordParseError(fmt.Sprintf("db %s: %s", stableName, sanitizeSnapshotError(err.Error(), "", workDir, stableName)))
		return false, nil
	}
	defer snap.Close()

	if err := checkSQLiteIntegrity(ctx, snap.DBPath, snap.HasWAL); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		sess.RecordParseError(fmt.Sprintf("db %s: %s", stableName, sanitizeSnapshotError(err.Error(), snap.DBPath, workDir, stableName)))
		return false, nil
	}

	res, err := agydecode.DecodeFile(ctx, snap.DBPath, agydecode.Options{
		AgyVersion:       harnessVersion,
		Dedupe:           sharedDedupe,
		DedupeUnverified: true,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		sess.RecordParseError(fmt.Sprintf("decode %s: %s", stableName, sanitizeSnapshotError(err.Error(), snap.DBPath, workDir, stableName)))
		return false, nil
	}

	for _, decErr := range res.Errors {
		sess.RecordParseError(fmt.Sprintf("%s row %d: %s", decErr.Source, decErr.RowID, sanitizeSnapshotError(decErr.Error, snap.DBPath, workDir, stableName)))
	}

	for _, rec := range res.Records {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if rec.Status == agydecode.StatusMalformed {
			msg := sanitizeSnapshotError(rec.Error, snap.DBPath, workDir, stableName)
			if msg == "" {
				msg = fmt.Sprintf("malformed %s row %d", rec.Source, rec.RowID)
			}
			sess.RecordParseError(msg)
			continue
		}

		// Timestamps must never be fabricated; skip records with no valid timestamp.
		if rec.Timestamp == nil || rec.Timestamp.IsZero() || rec.Timestamp.Year() < 1 {
			sess.RecordParseError(fmt.Sprintf("%s row %d: missing timestamp", rec.Source, rec.RowID))
			continue
		}
		eventTS := rec.Timestamp.UTC().Format(time.RFC3339Nano)

		rawModel := kit.CapIdentifier(strings.TrimSpace(rec.Model), kit.DefaultMaxIdentifierBytes)
		model, modelSource := kit.ResolveModel(rawModel)
		if rawModel != "" && sess.DefaultModel == "" {
			sess.DefaultModel = rawModel
		}

		dedupeKey := buildUsageDedupeKey(sess.SessionID, rec)
		tokenStatus := mapTokenStatus(rec)

		usageRec := telemetrycontract.UsageRecordInput{
			SessionID:   sess.SessionID,
			DedupeKey:   dedupeKey,
			EventTS:     eventTS,
			Model:       model,
			ModelSource: modelSource,
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			TokenStatus: tokenStatus,
			IsSubagent:  sess.IsSubagent,
			SubagentID:  sess.SubagentID,
		}
		if rec.Tokens != nil {
			usageRec.Input = kit.NonNegPtr(rec.Tokens.Input)
			usageRec.Output = kit.NonNegPtr(rec.Tokens.Output)
			usageRec.CacheRead = kit.NonNegPtr(rec.Tokens.CacheRead)
			usageRec.CacheWrite = kit.NonNegPtr(rec.Tokens.CacheWrite)
			usageRec.Reasoning = kit.NonNegPtr(rec.Tokens.Reasoning)
			if usageRec.Input != nil {
				if rec.Tokens.InputDerivation != "" {
					usageRec.InputDerivation = rec.Tokens.InputDerivation
				} else {
					usageRec.InputDerivation = telemetrycontract.InputDerivationReported
				}
			}
		}

		if err := em.EmitUsage(usageRec); err != nil {
			return true, err
		}

		// Record compact per-step usage for joining onto transcript steps.
		// Only records originating from the steps table share the transcript's
		// step_index coordinate space; gen_metadata.idx is a separate
		// generation index and must not attach to a transcript step_index.
		if dbUsageBySession != nil && rec.Source == agydecode.SourceSteps {
			byIdx := dbUsageBySession[sess.SessionID]
			if byIdx == nil {
				byIdx = make(map[int64][]dbStepUsage)
				dbUsageBySession[sess.SessionID] = byIdx
			}
			if len(byIdx) < maxDBJoinEntriesPerSession {
				byIdx[rec.Idx] = append(byIdx[rec.Idx], dbStepUsage{
					input:           usageRec.Input,
					output:          usageRec.Output,
					cacheRead:       usageRec.CacheRead,
					cacheWrite:      usageRec.CacheWrite,
					reasoning:       usageRec.Reasoning,
					inputDerivation: usageRec.InputDerivation,
					tokenStatus:     usageRec.TokenStatus,
					dedupeKey:       dedupeKey,
					model:           model,
				})
			}
		}
	}
	return true, nil
}

func buildUsageDedupeKey(sessionID string, rec agydecode.Record) string {
	if rec.SourceIdentity == telemetrycontract.SourceIdentityRequestID && rec.Identity != "" {
		if rec.IsDelta && rec.EmissionKey != "" {
			clean := strings.TrimPrefix(rec.EmissionKey, HarnessName+":")
			return kit.BuildDedupeKey(HarnessName, "delta", clean)
		}
		clean := strings.TrimPrefix(rec.Identity, HarnessName+":")
		return kit.BuildDedupeKey(HarnessName, clean)
	}
	return kit.BuildDedupeKey(
		HarnessName,
		"pos",
		sessionID,
		string(rec.Source),
		strconv.FormatInt(rec.RowID, 10),
		strconv.Itoa(rec.UsageIndex),
	)
}

func mapTokenStatus(rec agydecode.Record) string {
	if rec.Status == agydecode.StatusUnverified {
		return telemetrycontract.TokenStatusUnverified
	}
	tok := rec.Tokens
	if tok == nil {
		return telemetrycontract.TokenStatusNotReported
	}
	if tok.Input != nil && tok.Output != nil {
		return telemetrycontract.TokenStatusReported
	}
	if tok.Input != nil || tok.Output != nil || tok.CacheRead != nil || tok.CacheWrite != nil || tok.Reasoning != nil {
		return telemetrycontract.TokenStatusPartial
	}
	return telemetrycontract.TokenStatusNotReported
}

// transcriptLine is the type-tolerant wire shape of one line in
// brain/<conv-id>/.system_generated/logs/transcript_full.jsonl.
type transcriptLine struct {
	StepIndex kit.FlexInt64Ptr `json:"step_index"`
	Type      kit.FlexString   `json:"type"`
	Source    kit.FlexString   `json:"source"`
	Status    kit.FlexString   `json:"status"`
	CreatedAt json.RawMessage  `json:"created_at"`
	Content   json.RawMessage  `json:"content"`
	Thinking  kit.FlexString   `json:"thinking"`
	Model     kit.FlexString   `json:"model"`
	ToolCalls json.RawMessage  `json:"tool_calls"`
	Error     kit.FlexString   `json:"error"`
	ExitCode  kit.FlexInt64Ptr `json:"exit_code"`
}

type transcriptToolCall struct {
	Name kit.FlexString  `json:"name"`
	Args json.RawMessage `json:"args"`
}

type snapshotKey struct {
	hasIndex bool
	stepIdx  int64
	typ      string
	source   string
}

type pendingSnapshot struct {
	key  snapshotKey
	line transcriptLine
	size int
}

type pendingAgentStep struct {
	step           *atifv18.Step
	pendingCallIDs []string
	nextObsCallIdx int
	obsResultCount int
	bufferedBytes  int
}

func (c *Converter) processTranscriptFile(
	ctx context.Context,
	em *kit.Emitter,
	sess *kit.Session,
	file convert.File,
	dbUsageByIdx map[int64][]dbStepUsage,
	emittedKeys *kit.BoundedSet,
) error {
	if file.Reader == nil {
		return nil
	}

	br := bufio.NewReaderSize(file.Reader, 64*1024)
	var (
		lineNo            int
		pendingSnaps      []pendingSnapshot
		pendingSnapsBytes int
		pendingAgent      *pendingAgentStep
	)

	flushPendingAgent := func() error {
		if pendingAgent == nil {
			return nil
		}
		step := pendingAgent.step
		pendingAgent = nil
		return em.EmitStep(sess.SessionID, step)
	}

	emitTranscriptRecord := func(rec transcriptLine) error {
		ts := parseTranscriptTimestamp(rec.CreatedAt)
		typ := strings.ToUpper(strings.TrimSpace(string(rec.Type)))
		src := strings.ToUpper(strings.TrimSpace(string(rec.Source)))

		switch {
		case typ == "USER_INPUT" || (typ == "" && src == "USER_EXPLICIT"):
			if err := flushPendingAgent(); err != nil {
				return err
			}
			text := extractTranscriptContent(rec.Content)
			step := &atifv18.Step{
				StepID:    em.Sessions().NextStepID(sess.SessionID),
				Timestamp: kit.OptStrPtr(ts),
				Source:    "user",
				Message:   atifv18.TextMessage(text),
			}
			return em.EmitStep(sess.SessionID, step)

		case typ == "PLANNER_RESPONSE":
			if err := flushPendingAgent(); err != nil {
				return err
			}
			text := extractTranscriptContent(rec.Content)
			thinking := string(rec.Thinking)
			rawModel := kit.CapIdentifier(strings.TrimSpace(string(rec.Model)), kit.DefaultMaxIdentifierBytes)
			if rawModel != "" && sess.DefaultModel == "" {
				sess.DefaultModel = rawModel
			}

			var stepIdx int64
			if rec.StepIndex.Val != nil {
				stepIdx = *rec.StepIndex.Val
			}
			toolCalls, callIDs := parseTranscriptToolCalls(rec.ToolCalls, stepIdx)

			calls := 1
			step := &atifv18.Step{
				StepID:           em.Sessions().NextStepID(sess.SessionID),
				Timestamp:        kit.OptStrPtr(ts),
				Source:           "agent",
				ModelName:        kit.OptStrPtr(rawModel),
				Message:          atifv18.TextMessage(text),
				ReasoningContent: kit.OptStrPtr(thinking),
				ToolCalls:        toolCalls,
				LLMCallCount:     &calls,
			}

			if rec.StepIndex.Val != nil && len(dbUsageByIdx) > 0 {
				if usages, ok := dbUsageByIdx[*rec.StepIndex.Val]; ok && len(usages) > 0 {
					attachDBUsageToStep(step, usages)
					if step.ModelName == nil && usages[0].model != "" && usages[0].model != "unknown" {
						m := usages[0].model
						step.ModelName = &m
					}
					// Consume once so a replay/duplicate cannot attach twice.
					delete(dbUsageByIdx, *rec.StepIndex.Val)
				}
			}

			if len(callIDs) > 0 {
				pendingAgent = &pendingAgentStep{
					step:           step,
					pendingCallIDs: callIDs,
					bufferedBytes:  len(text) + len(thinking),
				}
				return nil
			}
			return em.EmitStep(sess.SessionID, step)

		default:
			// Tool observation / GENERIC / system output.
			obsText := formatObservationContent(rec)
			if pendingAgent != nil {
				if pendingAgent.obsResultCount < maxObsResultsPerStep &&
					len(obsText) <= telemetrycontract.MaxNormalizerLineBytes &&
					pendingAgent.bufferedBytes+len(obsText) <= maxPendingTranscriptBytes {
					var sourceCallID *string
					if pendingAgent.nextObsCallIdx < len(pendingAgent.pendingCallIDs) {
						cid := pendingAgent.pendingCallIDs[pendingAgent.nextObsCallIdx]
						sourceCallID = &cid
						pendingAgent.nextObsCallIdx++
					}
					msg := atifv18.TextMessage(obsText)
					if pendingAgent.step.Observation == nil {
						pendingAgent.step.Observation = &atifv18.Observation{}
					}
					pendingAgent.step.Observation.Results = append(pendingAgent.step.Observation.Results, atifv18.ObservationResult{
						SourceCallID: sourceCallID,
						Content:      &msg,
					})
					pendingAgent.obsResultCount++
					pendingAgent.bufferedBytes += len(obsText)
					return nil
				}
				sess.AddStat("pending_buffer_evictions", 1)
			}
			if err := flushPendingAgent(); err != nil {
				return err
			}
			if obsText == "" && typ == "" {
				return nil
			}
			stepSource := "agent"
			if src == "SYSTEM" {
				stepSource = "system"
			}
			msg := atifv18.TextMessage(obsText)
			step := &atifv18.Step{
				StepID:    em.Sessions().NextStepID(sess.SessionID),
				Timestamp: kit.OptStrPtr(ts),
				Source:    stepSource,
				Message:   atifv18.TextMessage(obsText),
				Observation: &atifv18.Observation{
					Results: []atifv18.ObservationResult{
						{Content: &msg},
					},
				},
			}
			return em.EmitStep(sess.SessionID, step)
		}
	}

	dedupeKeyString := func(k snapshotKey) string {
		return fmt.Sprintf("%t:%d:%s:%s", k.hasIndex, k.stepIdx, k.typ, k.source)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawLine, truncated, rerr := readBoundedLine(br, maxTranscriptLineBytes)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return fmt.Errorf("read transcript %s: %w", file.NativeRelativePath, rerr)
		}
		if len(rawLine) == 0 && errors.Is(rerr, io.EOF) {
			break
		}
		lineNo++
		if truncated {
			sess.RecordParseError(fmt.Sprintf("transcript line %d: line exceeds %d byte limit", lineNo, maxTranscriptLineBytes))
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}

		var rec transcriptLine
		if err := json.Unmarshal(trimmed, &rec); err != nil {
			sess.RecordParseError(fmt.Sprintf("transcript line %d: %v", lineNo, err))
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}

		key := snapshotKey{
			hasIndex: rec.StepIndex.Val != nil,
			typ:      strings.ToUpper(strings.TrimSpace(string(rec.Type))),
			source:   strings.ToUpper(strings.TrimSpace(string(rec.Source))),
		}
		if rec.StepIndex.Val != nil {
			key.stepIdx = *rec.StepIndex.Val
		}
		status := strings.ToUpper(strings.TrimSpace(string(rec.Status)))

		// Non-terminal snapshots (RUNNING / PENDING) are buffered in a count-
		// and byte-bounded window and tombstoned when a newer snapshot for the
		// same (step_index, type, source) arrives (Harbor antigravity_cli.py:930-947).
		if key.hasIndex && (status == "RUNNING" || status == "PENDING") {
			if emittedKeys.Has(dedupeKeyString(key)) {
				if errors.Is(rerr, io.EOF) {
					break
				}
				continue
			}
			lineSize := len(trimmed)
			replaced := false
			for i := range pendingSnaps {
				if pendingSnaps[i].key == key {
					pendingSnapsBytes -= pendingSnaps[i].size
					pendingSnaps[i].line = rec
					pendingSnaps[i].size = lineSize
					pendingSnapsBytes += lineSize
					replaced = true
					break
				}
			}
			if !replaced {
				// Evict oldest pending snapshots until both count and byte
				// budgets have room (keeps buffered heap <= maxPendingTranscriptBytes).
				for len(pendingSnaps) > 0 && (len(pendingSnaps) >= maxPendingSnapshots || pendingSnapsBytes+lineSize > maxPendingTranscriptBytes) {
					oldest := pendingSnaps[0]
					pendingSnaps = pendingSnaps[1:]
					pendingSnapsBytes -= oldest.size
					sess.AddStat("pending_buffer_evictions", 1)
					kStr := dedupeKeyString(oldest.key)
					if !emittedKeys.Has(kStr) {
						emittedKeys.Add(kStr)
						if err := emitTranscriptRecord(oldest.line); err != nil {
							return err
						}
					}
				}
				if lineSize > maxPendingTranscriptBytes/2 {
					// Single oversized RUNNING line: emit immediately instead of
					// holding megabytes in the pending window (Emitter degrades
					// >1 MiB steps with counted degraded_records).
					kStr := dedupeKeyString(key)
					if !emittedKeys.Has(kStr) {
						emittedKeys.Add(kStr)
						if err := emitTranscriptRecord(rec); err != nil {
							return err
						}
					}
				} else {
					pendingSnaps = append(pendingSnaps, pendingSnapshot{key: key, line: rec, size: lineSize})
					pendingSnapsBytes += lineSize
				}
			}
		} else {
			// Terminal (or unindexed) line: remove any earlier non-terminal
			// snapshot for this key, skip if already emitted across generations.
			if key.hasIndex {
				for i := range pendingSnaps {
					if pendingSnaps[i].key == key {
						pendingSnapsBytes -= pendingSnaps[i].size
						pendingSnaps = append(pendingSnaps[:i], pendingSnaps[i+1:]...)
						break
					}
				}
				kStr := dedupeKeyString(key)
				if emittedKeys.Has(kStr) {
					if errors.Is(rerr, io.EOF) {
						break
					}
					continue
				}
				emittedKeys.Add(kStr)
			}
			if err := emitTranscriptRecord(rec); err != nil {
				return err
			}
		}

		if errors.Is(rerr, io.EOF) {
			break
		}
	}

	// Close any open pendingAgent BEFORE flushing leftover EOF RUNNING-only
	// snapshots so earlier RUNNING records cannot attach as observations to a
	// later agent step.
	if err := flushPendingAgent(); err != nil {
		return err
	}

	// Flush any remaining non-terminal snapshots in arrival order at EOF.
	for _, ps := range pendingSnaps {
		kStr := dedupeKeyString(ps.key)
		if emittedKeys.Has(kStr) {
			continue
		}
		emittedKeys.Add(kStr)
		if err := emitTranscriptRecord(ps.line); err != nil {
			return err
		}
	}

	return flushPendingAgent()
}

// readBoundedLine reads up to maxBytes of the next '\n'-terminated line from br.
// If a line exceeds maxBytes, the remaining bytes up to the next '\n' (or EOF)
// are drained without buffering and truncated=true is returned.
func readBoundedLine(br *bufio.Reader, maxBytes int) (line []byte, truncated bool, err error) {
	for {
		frag, isPrefix, rerr := br.ReadLine()
		if !truncated {
			if len(line)+len(frag) > maxBytes {
				truncated = true
				line = nil
			} else if len(frag) > 0 {
				line = append(line, frag...)
			}
		}
		if rerr != nil {
			return line, truncated, rerr
		}
		if !isPrefix {
			return line, truncated, nil
		}
	}
}

func attachDBUsageToStep(step *atifv18.Step, usages []dbStepUsage) {
	if step == nil || len(usages) == 0 {
		return
	}
	var (
		sumIn, sumOut, sumCR, sumCW, sumReas int64
		hasIn, hasOut, hasCR, hasCW, hasReas bool
		overflow                             bool
	)
	addChecked := func(dst *int64, src *int64, has *bool) {
		if src == nil || *src < 0 {
			return
		}
		if *dst > math.MaxInt64-*src {
			overflow = true
			return
		}
		*dst += *src
		*has = true
	}
	for _, u := range usages {
		addChecked(&sumIn, u.input, &hasIn)
		addChecked(&sumOut, u.output, &hasOut)
		addChecked(&sumCR, u.cacheRead, &hasCR)
		addChecked(&sumCW, u.cacheWrite, &hasCW)
		addChecked(&sumReas, u.reasoning, &hasReas)
	}
	if overflow || (!hasIn && !hasOut && !hasCR && !hasCW && !hasReas) {
		return
	}

	m := &atifv18.Metrics{}
	if hasIn || hasCR || hasCW {
		if sumIn <= math.MaxInt64-sumCR && sumIn+sumCR <= math.MaxInt64-sumCW {
			p := sumIn + sumCR + sumCW
			m.PromptTokens = &p
		}
	}
	if hasOut {
		o := sumOut
		m.CompletionTokens = &o
	}
	if hasCR {
		cr := sumCR
		m.CachedTokens = &cr
	}
	step.Metrics = m

	scionExtra := map[string]any{}
	if hasIn {
		scionExtra["input"] = sumIn
	}
	if hasOut {
		scionExtra["output"] = sumOut
	}
	if hasCR {
		scionExtra["cache_read"] = sumCR
	}
	if hasCW {
		scionExtra["cache_write"] = sumCW
	}
	if hasReas {
		scionExtra["reasoning"] = sumReas
	}
	first := usages[0]
	if first.inputDerivation != "" {
		scionExtra["input_derivation"] = first.inputDerivation
	}
	if first.tokenStatus != "" {
		scionExtra["token_status"] = first.tokenStatus
	}
	if first.dedupeKey != "" {
		scionExtra["dedupe_key"] = first.dedupeKey
	}
	if len(scionExtra) > 0 {
		step.Extra = kit.EnsureExtraMap(step.Extra)
		step.Extra["scion"] = scionExtra
	}
}

// parseTranscriptTimestamp parses created_at as RFC3339 string or numeric Unix
// seconds/milliseconds, returning canonical UTC RFC3339Nano or "" (never
// fabricating synthetic timestamps).
func parseTranscriptTimestamp(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ""
		}
		if norm := kit.NormalizeTimestampStrict(s); norm != "" {
			return norm
		}
		// Some logs quote numeric epoch timestamps.
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return epochFloatToRFC3339(f)
		}
		return ""
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err == nil {
		return epochFloatToRFC3339(f)
	}
	return ""
}

func epochFloatToRFC3339(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return ""
	}
	var sec, nsec int64
	if v >= 1e12 {
		// Milliseconds since Unix epoch.
		ms := int64(math.Round(v))
		sec = ms / 1000
		nsec = (ms % 1000) * 1e6
	} else {
		secFloat, frac := math.Modf(v)
		sec = int64(secFloat)
		nsec = int64(math.Round(frac * 1e9))
	}
	t := time.Unix(sec, nsec).UTC()
	if t.Year() < 1970 || t.Year() > 9999 {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

func extractTranscriptContent(raw json.RawMessage) string {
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
		var arr []json.RawMessage
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			var parts []string
			for _, item := range arr {
				if s := extractTranscriptContent(item); s != "" {
					parts = append(parts, s)
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	if trimmed[0] == '{' {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			for _, k := range []string{"text", "content", "output", "message"} {
				if v, ok := obj[k]; ok {
					if s := extractTranscriptContent(v); s != "" {
						return s
					}
				}
			}
		}
	}
	return string(trimmed)
}

func formatObservationContent(rec transcriptLine) string {
	var parts []string
	if content := extractTranscriptContent(rec.Content); content != "" {
		parts = append(parts, content)
	}
	if errText := strings.TrimSpace(string(rec.Error)); errText != "" {
		parts = append(parts, "error: "+errText)
	}
	if rec.ExitCode.Val != nil {
		parts = append(parts, fmt.Sprintf("exit_code=%d", *rec.ExitCode.Val))
	}
	return strings.Join(parts, "\n")
}

func parseTranscriptToolCalls(raw json.RawMessage, stepIdx int64) ([]atifv18.ToolCall, []string) {
	var items []json.RawMessage
	if !kit.DecodeJSONArrayIfArray(raw, &items) || len(items) == 0 {
		return nil, nil
	}
	var (
		out []atifv18.ToolCall
		ids []string
	)
	for i, item := range items {
		var tc transcriptToolCall
		if err := json.Unmarshal(item, &tc); err != nil {
			continue
		}
		name := kit.CapIdentifier(strings.TrimSpace(string(tc.Name)), kit.DefaultMaxIdentifierBytes)
		if name == "" {
			name = "unknown_tool"
		}
		callID := fmt.Sprintf("call_%d_%d", stepIdx, i)
		var args map[string]any
		if !kit.DecodeJSONObjectIfObject(tc.Args, &args) || args == nil {
			args = map[string]any{}
		}
		out = append(out, atifv18.ToolCall{
			ToolCallID:   callID,
			FunctionName: name,
			Arguments:    args,
		})
		ids = append(ids, callID)
	}
	return out, ids
}

func isDBArtifact(relPath string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(relPath)), ".db")
}

func convIDFromDBPath(relPath string) string {
	base := path.Base(strings.TrimSpace(relPath))
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" || stem == "." || stem == "/" {
		return "antigravity-db"
	}
	return stem
}

func convIDFromTranscriptPath(relPath string) string {
	clean := path.Clean(strings.TrimSpace(relPath))
	const marker = ".gemini/antigravity-cli/brain/"
	if idx := strings.Index(clean, marker); idx >= 0 {
		rest := clean[idx+len(marker):]
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			return rest[:slash]
		}
	}
	// Fallback: look for "/brain/<conv-id>/" anywhere in path.
	parts := strings.Split(clean, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "brain" && parts[i+1] != "" && parts[i+1] != "." && parts[i+1] != ".." {
			return parts[i+1]
		}
	}
	base := path.Base(clean)
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" || stem == "." || stem == "/" {
		return "antigravity-transcript"
	}
	return stem
}
