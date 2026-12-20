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

// Package stream implements the convert job's per-line JSONL output stream
// parser and ATIF-v1.8 trajectory assembler with zero Hub, broker, or storage
// client dependencies. Both pkg/trajectory/convjob (production) and
// pkg/trajectory/convert/kit/kittest (conformance/fuzz oracle) execute this
// single acceptance path.
package stream

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	v1_8 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

const (
	// MaxNormalizerStateBytes caps the serialized opaque state object (1 MiB).
	MaxNormalizerStateBytes = 1 << 20

	// MaxATIFAccumulationBytes caps per-session spooled ATIF steps (64 MiB).
	// Exceeding this cap degrades only that session to an index-only entry
	// (atif_object: null) so Tier A usage_records are never lost.
	MaxATIFAccumulationBytes = 64 << 20

	// MaxSessionIDBytes caps raw session_id length (contract-v3 §F). Longer
	// values are deterministically hashed to "h:<sha256-32-hex>" at the parse
	// boundary so attacker-controlled IDs cannot bypass memory budgets.
	MaxSessionIDBytes = 256

	// DefaultMaxSessionsPerRun caps full ATIF-emitting sessions per run
	// (contract-v3 §F). Sessions beyond this cap degrade immediately to
	// index-only entries with a counted reason.
	DefaultMaxSessionsPerRun = 10_000

	// DefaultMaxRunMemoryBytes caps per-run tracked parent memory (128 MiB).
	DefaultMaxRunMemoryBytes = 128 << 20

	// maxErrorSnippetBytes caps stored first_error strings per session/run.
	maxErrorSnippetBytes = 256

	// estimatedBytesPerDedupeEntry is the conservative per-request parent
	// memory cost of seenDedupeKeys (map[[16]byte]struct{}).
	estimatedBytesPerDedupeEntry = 32

	// sessionStructOverheadBytes is the fixed struct/map overhead charged per
	// session in addition to exact attacker-controlled string/extra byte sizes.
	sessionStructOverheadBytes = 256

	// sessionErrorOverheadBytes is the fixed struct/map overhead charged per
	// sessionErrors entry in addition to exact key and first_error byte sizes.
	sessionErrorOverheadBytes = 64

	// maxOpenStepWriters caps simultaneously buffered ATIF step writers
	// (64 KiB each = max 512 KiB bufio memory) regardless of session count.
	// Eviction flushes the buffer without closing unlinked O_TMPFILE FDs.
	maxOpenStepWriters = 8

	// Spool mode values reported on ParsedOutput.SpoolMode and RunOutcome.SpoolMode.
	// On filesystems without O_TMPFILE support (such as overlayfs /tmp), spools
	// fall back to create_unlink and in-place tampering is detected on read-back
	// via parent-held size+SHA-256 verification (failing closed with
	// ErrSpoolIntegrity) rather than prevented by path absence.
	SpoolModeOTmpfile     = "o_tmpfile"
	SpoolModeCreateUnlink = "create_unlink"
	SpoolModeNamed        = "named"
)

// ErrProtocol marks permanent converter stdout protocol violations.
var ErrProtocol = errors.New("protocol error")

// ErrBudgetExceeded marks per-run parent memory budget exhaustion.
var ErrBudgetExceeded = errors.New("memory budget exceeded")

// ErrSpoolIntegrity marks a parent-side spool read-back SHA-256 or length
// mismatch (for example, tampering by a same-UID subprocess).
var ErrSpoolIntegrity = errors.New("spool integrity error")

type wrappedSentinelError struct {
	sentinel error
	err      error
}

func (e *wrappedSentinelError) Error() string { return e.err.Error() }
func (e *wrappedSentinelError) Unwrap() error { return e.err }
func (e *wrappedSentinelError) Is(target error) bool {
	return target == e.sentinel
}

func protocolErr(err error) error {
	return &wrappedSentinelError{sentinel: ErrProtocol, err: err}
}

func budgetErr(err error) error {
	return &wrappedSentinelError{sentinel: ErrBudgetExceeded, err: err}
}

func spoolIntegrityErr(err error) error {
	return &wrappedSentinelError{sentinel: ErrSpoolIntegrity, err: err}
}

type hashingWriter struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (hw *hashingWriter) Write(p []byte) (int, error) {
	n, err := hw.w.Write(p)
	if n > 0 {
		_, _ = hw.h.Write(p[:n])
		hw.n += int64(n)
	}
	return n, err
}

type countingHashReader struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (cr *countingHashReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	if n > 0 {
		_, _ = cr.h.Write(p[:n])
		cr.n += int64(n)
	}
	return n, err
}

// ATIFValidationError distinguishes ATIF schema-validation failures (which
// degrade only that session to index-only) from local I/O errors during ATIF
// assembly (which must fail the run as transient so a complete release is
// never published with a degraded session due to ENOSPC/I/O).
type ATIFValidationError struct {
	Err error
}

func (e *ATIFValidationError) Error() string { return e.Err.Error() }
func (e *ATIFValidationError) Unwrap() error { return e.Err }

// NormalizeSessionID enforces contract-v3 §F's 256-byte cap on session_id by
// hashing longer values deterministically to "h:<32-hex-sha256-prefix>".
func NormalizeSessionID(id string) string {
	if len(id) <= MaxSessionIDBytes {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h:" + hex.EncodeToString(sum[:16])
}

// TruncateErrorSnippet truncates an error string to 256 bytes.
func TruncateErrorSnippet(s string) string {
	if len(s) <= maxErrorSnippetBytes {
		return s
	}
	return s[:maxErrorSnippetBytes]
}

// ParsedOutput holds the validated, spooled output of a single converter run.
type ParsedOutput struct {
	SpoolMode            string
	UsageSpoolPath       string
	UsageSpoolFile       *os.File
	UsageSpoolBytes      int64
	UsageSpoolSHA256     string
	UsageRecordCount     int
	Sessions             map[string]*SessionAccum
	SessionErrors        map[string]*telemetrycontract.ParseErrorSummary
	StrippedDims         int
	DroppedLines         int
	FirstDropErr         string
	DuplicateUsageMerged int
}

// SessionAccum tracks one session's metadata, spooled ATIF steps, and metrics.
type SessionAccum struct {
	Meta             telemetrycontract.SessionMeta
	MetaV2           telemetrycontract.SessionMetaV2
	TrajectoryID     string
	HasMeta          bool
	StepsFile        string
	StepsHandle      *os.File
	StepsSHA256      string
	StepsBytes       int64
	StepCount        int
	DroppedStepCount int
	ATIFDegraded     bool
	OverSessionCap   bool
	PrevStepID       int
	PromptSum        int64
	CompSum          int64
	CachedSum        int64
	CacheWriteSum    int64
	ReasoningSum     int64
	CostSum          float64
	DurationMSSum    float64
	LLMCallCount     int
	HasPrompt        bool
	HasComp          bool
	HasCached        bool
	HasCacheWrite    bool
	HasReasoning     bool
	HasCost          bool
	HasDuration      bool
	FirstStartTime   string
	LastEndTime      string

	stepsHash       hash.Hash
	overflowFile    *os.File
	overflowOrdinal uint32
}

// HasStepSpool reports whether this session has an attached step spool (an
// unlinked O_TMPFILE handle, a shared overflow O_TMPFILE, or a named file).
func (sa *SessionAccum) HasStepSpool() bool {
	return sa.StepsHandle != nil || sa.overflowFile != nil || sa.StepsFile != ""
}

// ShouldEmitATIF reports whether this session is eligible for an ATIF object.
func (sa *SessionAccum) ShouldEmitATIF() bool {
	return sa.StepCount > 0 && sa.DroppedStepCount == 0 && !sa.ATIFDegraded
}

type openStepWriter struct {
	file     *os.File
	buf      *bufio.Writer
	unlinked bool
}

// Parser parses converter JSONL stdout incrementally without holding a run's
// usage records or ATIF steps in memory. Validated usage records are spooled
// straight to an unlinked anonymous file while deduplication tracks only a
// 16-byte truncated SHA-256 per unique dedupe_key.
type Parser struct {
	harness            string
	atifSchemaVersion  string
	stepsDir           string
	usageSpoolPath     string
	usageSpoolFile     *os.File
	usageSpoolHW       *hashingWriter
	usageSpoolWriter   *bufio.Writer
	spoolBytesWritten  atomic.Int64
	spoolFDsMu         sync.Mutex
	openSpoolFDs       []*os.File
	out                *ParsedOutput
	seenDedupeKeys     map[[16]byte]struct{}
	stepWriters        map[string]*openStepWriter
	stepWriterOrder    []string
	unlinkedStepFDs    int
	maxUnlinkedStepFDs int
	overflowStepFile   *os.File
	overflowStepPath   string
	overflowStepWriter *bufio.Writer
	overflowNextOrd    uint32
	maxRunMemoryBytes  int64
	maxATIFBytes       int64
	maxSessionsPerRun  int
	trackedBytes       int64
	sawParsedOffsets   bool
	sawState           bool
	linesSeen          int
	closed             bool
	onLineHook         func([]byte) error
}

// NewParser initializes a streaming converter output parser. The usage spool
// file is created in filepath.Dir(usageSpoolPath) and immediately unlinked on
// Unix so same-UID converter subprocesses cannot open or overwrite it by path.
func NewParser(harness, stepsDir, usageSpoolPath string, maxRunMemoryBytes, maxATIFBytes int64, maxSessionsPerRun int) (*Parser, error) {
	spoolDir := filepath.Dir(usageSpoolPath)
	f, namedPath, spoolMode, err := OpenUnlinkedSpoolFileWithMode(spoolDir, "usage-spool-*.jsonl")
	if err != nil {
		return nil, fmt.Errorf("create usage spool: %w", err)
	}
	if maxATIFBytes <= 0 {
		maxATIFBytes = MaxATIFAccumulationBytes
	}
	if maxSessionsPerRun <= 0 {
		maxSessionsPerRun = DefaultMaxSessionsPerRun
	}
	hw := &hashingWriter{w: f, h: sha256.New()}
	return &Parser{
		harness:           harness,
		atifSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		stepsDir:          stepsDir,
		usageSpoolPath:    namedPath,
		usageSpoolFile:    f,
		usageSpoolHW:      hw,
		usageSpoolWriter:  bufio.NewWriterSize(hw, 64*1024),
		out: &ParsedOutput{
			SpoolMode:      spoolMode,
			UsageSpoolPath: namedPath,
			UsageSpoolFile: f,
			Sessions:       make(map[string]*SessionAccum),
			SessionErrors:  make(map[string]*telemetrycontract.ParseErrorSummary),
		},
		seenDedupeKeys:     make(map[[16]byte]struct{}),
		stepWriters:        make(map[string]*openStepWriter, maxOpenStepWriters),
		maxUnlinkedStepFDs: maxUnlinkedStepFDsForProcess(),
		maxRunMemoryBytes:  maxRunMemoryBytes,
		maxATIFBytes:       maxATIFBytes,
		maxSessionsPerRun:  maxSessionsPerRun,
		openSpoolFDs:       []*os.File{f},
	}, nil
}

// SpoolMode returns the active spool creation mode (SpoolModeOTmpfile,
// SpoolModeCreateUnlink, or SpoolModeNamed) used for this parser's spools.
func (p *Parser) SpoolMode() string {
	if p == nil || p.out == nil {
		return ""
	}
	return p.out.SpoolMode
}

// SetATIFSchemaVersion configures the target ATIF schema version ("ATIF-v1.8"
// or "ATIF-v2.0") expected on converter stdout. Defaults to ATIF-v1.8.
func (p *Parser) SetATIFSchemaVersion(v string) {
	if v == "" {
		v = telemetrycontract.ATIFSchemaVersionV18
	}
	p.atifSchemaVersion = v
}

// SetOnLineHook installs an optional hook invoked on every raw line before
// parsing (used by tests to inject mid-stream faults).
func (p *Parser) SetOnLineHook(fn func([]byte) error) {
	p.onLineHook = fn
}

func dedupeKeyHash(dedupeKey string) [16]byte {
	sum := sha256.Sum256([]byte(dedupeKey))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

func (p *Parser) chargeMemory(additional int64) error {
	if additional <= 0 {
		return nil
	}
	if p.maxRunMemoryBytes > 0 && p.trackedBytes+additional > p.maxRunMemoryBytes {
		return budgetErr(fmt.Errorf("per-run memory budget exceeded (%d bytes limit; %d tracked, %d usage records, %d sessions)",
			p.maxRunMemoryBytes, p.trackedBytes+additional, len(p.seenDedupeKeys), len(p.out.Sessions)))
	}
	p.trackedBytes += additional
	return nil
}

// SpoolBytesWritten returns the cumulative number of logical bytes written by
// the parent stream parser to its usage and ATIF step spools so far. Safe to
// call concurrently from a live disk-quota monitor while ProcessLine is active.
func (p *Parser) SpoolBytesWritten() int64 {
	return p.spoolBytesWritten.Load()
}

func (p *Parser) registerSpoolFD(f *os.File) {
	if f == nil {
		return
	}
	p.spoolFDsMu.Lock()
	p.openSpoolFDs = append(p.openSpoolFDs, f)
	p.spoolFDsMu.Unlock()
}

func (p *Parser) unregisterSpoolFD(f *os.File) {
	if f == nil {
		return
	}
	p.spoolFDsMu.Lock()
	for i, cur := range p.openSpoolFDs {
		if cur == f {
			p.openSpoolFDs[i] = p.openSpoolFDs[len(p.openSpoolFDs)-1]
			p.openSpoolFDs[len(p.openSpoolFDs)-1] = nil
			p.openSpoolFDs = p.openSpoolFDs[:len(p.openSpoolFDs)-1]
			break
		}
	}
	p.spoolFDsMu.Unlock()
}

// SpoolAllocatedBytes returns the sum of on-disk allocated bytes (fstat
// Blocks*512) across all currently open parent spool file descriptors, along
// with the number of open spool descriptors. Safe to call concurrently from a
// live disk-quota monitor while ProcessLine is active.
func (p *Parser) SpoolAllocatedBytes() (allocatedBytes int64, openSpools int) {
	p.spoolFDsMu.Lock()
	defer p.spoolFDsMu.Unlock()
	var total int64
	for _, f := range p.openSpoolFDs {
		total += fileAllocatedBytes(f)
	}
	return total, len(p.openSpoolFDs)
}

// Close flushes and closes all open spool file writers and unlinked spool
// descriptors. Callers that need to read ParsedOutput spools after Finalize
// must keep the Parser open until read-back finishes (e.g. via defer p.Close()).
func (p *Parser) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	p.spoolFDsMu.Lock()
	p.openSpoolFDs = nil
	p.spoolFDsMu.Unlock()
	var firstErr error
	if p.usageSpoolWriter != nil {
		if err := p.usageSpoolWriter.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.usageSpoolWriter = nil
	}
	if p.usageSpoolFile != nil {
		if err := p.usageSpoolFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.usageSpoolFile = nil
		if p.out != nil {
			p.out.UsageSpoolFile = nil
		}
	}
	if p.usageSpoolPath != "" {
		_ = os.Remove(p.usageSpoolPath)
	}
	if p.overflowStepWriter != nil {
		if err := p.overflowStepWriter.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.overflowStepWriter = nil
	}
	if p.overflowStepFile != nil {
		if err := p.overflowStepFile.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.overflowStepFile = nil
	}
	if p.overflowStepPath != "" {
		_ = os.Remove(p.overflowStepPath)
		p.overflowStepPath = ""
	}
	closedFiles := make(map[*os.File]struct{}, len(p.stepWriters))
	for id, w := range p.stepWriters {
		if err := w.buf.Flush(); err != nil && firstErr == nil {
			firstErr = err
		}
		if w.file != nil {
			closedFiles[w.file] = struct{}{}
			if err := w.file.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(p.stepWriters, id)
	}
	p.stepWriterOrder = nil
	if p.out != nil {
		for _, sa := range p.out.Sessions {
			if sa.StepsHandle != nil {
				if _, already := closedFiles[sa.StepsHandle]; !already {
					if err := sa.StepsHandle.Close(); err != nil && firstErr == nil {
						firstErr = err
					}
				}
				sa.StepsHandle = nil
			}
			sa.overflowFile = nil
		}
	}
	return firstErr
}

func (p *Parser) writeStepLine(sessionID string, sa *SessionAccum, line []byte) error {
	// If this session already uses the shared O_TMPFILE overflow spool, append
	// a framed record [uint32 ordinal][uint32 payloadLen][line+'\n'].
	if sa.overflowFile != nil {
		return p.writeOverflowStepLine(sa, line)
	}
	w, ok := p.stepWriters[sessionID]
	if !ok {
		if sa.StepsHandle == nil && sa.StepsFile == "" {
			if p.unlinkedStepFDs < p.maxUnlinkedStepFDs {
				f, namedPath, err := OpenUnlinkedSpoolFile(p.stepsDir, "atif-step-*.jsonl")
				if err != nil {
					return err
				}
				sa.StepsHandle = f
				sa.StepsFile = namedPath
				p.unlinkedStepFDs++
				p.registerSpoolFD(f)
			} else {
				// Past the per-session FD budget: spill into a single shared
				// O_TMPFILE overflow spool so NO named step file is ever created.
				if p.overflowStepFile == nil {
					f, namedPath, err := OpenUnlinkedSpoolFile(p.stepsDir, "atif-steps-overflow-*.bin")
					if err != nil {
						return err
					}
					p.overflowStepFile = f
					p.overflowStepPath = namedPath
					p.overflowStepWriter = bufio.NewWriterSize(f, 64*1024)
					p.registerSpoolFD(f)
				}
				p.overflowNextOrd++
				sa.overflowOrdinal = p.overflowNextOrd
				sa.overflowFile = p.overflowStepFile
				return p.writeOverflowStepLine(sa, line)
			}
		}
		// Cap live 64 KiB bufio.Writers at maxOpenStepWriters (max 512 KiB).
		// Eviction flushes the buffer WITHOUT closing unlinked O_TMPFILE FDs.
		if len(p.stepWriters) >= maxOpenStepWriters && len(p.stepWriterOrder) > 0 {
			evictID := p.stepWriterOrder[0]
			p.stepWriterOrder = p.stepWriterOrder[1:]
			if ew, exists := p.stepWriters[evictID]; exists {
				fErr := ew.buf.Flush()
				var cErr error
				if !ew.unlinked {
					cErr = ew.file.Close()
				}
				delete(p.stepWriters, evictID)
				if fErr != nil {
					return fErr
				}
				if cErr != nil {
					return cErr
				}
			}
		}
		if sa.StepsHandle != nil {
			w = &openStepWriter{file: sa.StepsHandle, buf: bufio.NewWriterSize(sa.StepsHandle, 64*1024), unlinked: true}
		} else {
			f, err := os.OpenFile(sa.StepsFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return err
			}
			w = &openStepWriter{file: f, buf: bufio.NewWriterSize(f, 64*1024)}
		}
		p.stepWriters[sessionID] = w
		p.stepWriterOrder = append(p.stepWriterOrder, sessionID)
	}
	if _, err := w.buf.Write(line); err != nil {
		return err
	}
	if err := w.buf.WriteByte('\n'); err != nil {
		return err
	}
	if sa.stepsHash == nil {
		sa.stepsHash = sha256.New()
	}
	_, _ = sa.stepsHash.Write(line)
	_, _ = sa.stepsHash.Write([]byte{'\n'})
	return nil
}

func (p *Parser) writeOverflowStepLine(sa *SessionAccum, line []byte) error {
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], sa.overflowOrdinal)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(line)+1))
	if _, err := p.overflowStepWriter.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := p.overflowStepWriter.Write(line); err != nil {
		return err
	}
	if err := p.overflowStepWriter.WriteByte('\n'); err != nil {
		return err
	}
	// Count the 8-byte framing header (ProcessLine counts len(line)+1 after
	// writeStepLine returns nil).
	p.spoolBytesWritten.Add(int64(len(hdr)))
	if sa.stepsHash == nil {
		sa.stepsHash = sha256.New()
	}
	_, _ = sa.stepsHash.Write(line)
	_, _ = sa.stepsHash.Write([]byte{'\n'})
	return nil
}

func (p *Parser) closeAndRemoveStepWriter(sessionID string, sa *SessionAccum) {
	if w, ok := p.stepWriters[sessionID]; ok {
		_ = w.buf.Flush()
		p.unregisterSpoolFD(w.file)
		_ = w.file.Close()
		if w.unlinked && p.unlinkedStepFDs > 0 {
			p.unlinkedStepFDs--
		}
		if sa.StepsHandle == w.file {
			sa.StepsHandle = nil
		}
		delete(p.stepWriters, sessionID)
		for i, id := range p.stepWriterOrder {
			if id == sessionID {
				p.stepWriterOrder = append(p.stepWriterOrder[:i], p.stepWriterOrder[i+1:]...)
				break
			}
		}
	}
	if sa.StepsHandle != nil {
		p.unregisterSpoolFD(sa.StepsHandle)
		_ = sa.StepsHandle.Close()
		sa.StepsHandle = nil
		if p.unlinkedStepFDs > 0 {
			p.unlinkedStepFDs--
		}
	}
	if sa.StepsFile != "" {
		_ = os.Remove(sa.StepsFile)
		sa.StepsFile = ""
	}
	if sa.overflowFile == nil && sa.StepsBytes > 0 {
		// Release logical spool credit for per-session step files that were
		// closed/removed so degraded sessions cannot bank credit to launder
		// converter disk consumption. Overflow sessions' bytes remain in the
		// shared overflow file on disk and stay counted.
		p.spoolBytesWritten.Add(-sa.StepsBytes)
	}
	sa.overflowFile = nil
	sa.overflowOrdinal = 0
	sa.stepsHash = nil
	sa.StepsSHA256 = ""
}

func (p *Parser) getSession(rawSessionID string) (*SessionAccum, error) {
	sessionID := NormalizeSessionID(rawSessionID)
	sa, ok := p.out.Sessions[sessionID]
	if !ok {
		overCap := p.maxSessionsPerRun > 0 && len(p.out.Sessions) >= p.maxSessionsPerRun
		// Charge fixed struct overhead plus exact attacker-controlled key length
		// (plus a fixed 16-byte allowance for the deterministic step spool name).
		cost := sessionStructOverheadBytes + int64(len(sessionID)) + 16
		if err := p.chargeMemory(cost); err != nil {
			return nil, err
		}
		sa = &SessionAccum{
			Meta: telemetrycontract.SessionMeta{
				SessionID: sessionID,
			},
		}
		p.out.Sessions[sessionID] = sa
		if overCap {
			sa.ATIFDegraded = true
			sa.OverSessionCap = true
			sa.DroppedStepCount++
			if err := p.addSessionErrorsBudgeted(sessionID, 1, fmt.Sprintf("session count exceeds %d per-run cap", p.maxSessionsPerRun)); err != nil {
				return nil, err
			}
		}
	}
	return sa, nil
}

func (p *Parser) recordLineErr(sessionID, errMsg string) {
	errMsg = TruncateErrorSnippet(errMsg)
	p.out.DroppedLines++
	if p.out.FirstDropErr == "" {
		p.out.FirstDropErr = errMsg
	}
	if sessionID == "" {
		return
	}
	p.addSessionErrors(NormalizeSessionID(sessionID), 1, errMsg)
}

// AddSessionErrors records session-scoped parse errors without failing the run.
func (p *Parser) AddSessionErrors(sessionID string, count int, firstErr string) {
	_ = p.addSessionErrorsBudgeted(sessionID, count, firstErr)
}

func (p *Parser) addSessionErrors(sessionID string, count int, firstErr string) {
	p.AddSessionErrors(sessionID, count, firstErr)
}

func (p *Parser) addSessionErrorsBudgeted(sessionID string, count int, firstErr string) error {
	if count <= 0 || sessionID == "" {
		return nil
	}
	sessionID = NormalizeSessionID(sessionID)
	firstErr = TruncateErrorSnippet(firstErr)
	pe, ok := p.out.SessionErrors[sessionID]
	if !ok {
		cost := sessionErrorOverheadBytes + int64(len(sessionID)) + int64(len(firstErr))
		if err := p.chargeMemory(cost); err != nil {
			return err
		}
		pe = &telemetrycontract.ParseErrorSummary{}
		p.out.SessionErrors[sessionID] = pe
	} else if pe.FirstError == "" && firstErr != "" {
		if err := p.chargeMemory(int64(len(firstErr))); err != nil {
			return err
		}
	}
	pe.Count += count
	if pe.FirstError == "" && firstErr != "" {
		pe.FirstError = firstErr
	}
	return nil
}

// ProcessLine validates and ingests a single JSONL line from converter stdout.
func (p *Parser) ProcessLine(rawLine []byte) error {
	p.linesSeen++
	if p.onLineHook != nil {
		if err := p.onLineHook(rawLine); err != nil {
			return err
		}
	}
	line := bytes.TrimSpace(rawLine)
	if len(line) == 0 {
		return nil
	}
	if p.sawState {
		return protocolErr(fmt.Errorf("protocol error: output line %d appeared after final state line", p.linesSeen))
	}
	if len(line) > telemetrycontract.MaxNormalizerLineBytes {
		return protocolErr(fmt.Errorf("protocol error: line %d exceeds %d bytes", p.linesSeen, telemetrycontract.MaxNormalizerLineBytes))
	}

	var env struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return protocolErr(fmt.Errorf("protocol error: invalid JSON on line %d: %w", p.linesSeen, err))
	}
	normEnvSessionID := NormalizeSessionID(env.SessionID)

	switch env.Type {
	case "usage_record":
		rec, stripped, err := telemetrycontract.ValidateUsageRecordLine(line, p.harness)
		p.out.StrippedDims += stripped
		if err != nil {
			p.recordLineErr(normEnvSessionID, err.Error())
			return nil
		}
		rec.SessionID = NormalizeSessionID(rec.SessionID)
		key := dedupeKeyHash(rec.DedupeKey)
		if _, dup := p.seenDedupeKeys[key]; dup {
			// Contract-v3 §E: converters guarantee run-wide dedupe_key
			// uniqueness; duplicates are skipped and counted in stats.
			p.out.DuplicateUsageMerged++
			return nil
		}
		if err := p.chargeMemory(estimatedBytesPerDedupeEntry); err != nil {
			return err
		}
		p.seenDedupeKeys[key] = struct{}{}
		recBytes, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("marshal usage_record for spool: %w", err)
		}
		if _, err := p.usageSpoolWriter.Write(recBytes); err != nil {
			return fmt.Errorf("spool usage_record: %w", err)
		}
		if err := p.usageSpoolWriter.WriteByte('\n'); err != nil {
			return fmt.Errorf("spool usage_record newline: %w", err)
		}
		p.spoolBytesWritten.Add(int64(len(recBytes)) + 1)
		p.out.UsageRecordCount++

	case "atif_step":
		if p.atifSchemaVersion == telemetrycontract.ATIFSchemaVersionV20 {
			return protocolErr(fmt.Errorf("protocol error: unexpected atif_step line %d under %s", p.linesSeen, p.atifSchemaVersion))
		}
		if sa, ok := p.out.Sessions[normEnvSessionID]; ok && sa.ATIFDegraded {
			// Session already degraded (e.g. exceeded ATIF cap or session count
			// cap); count and skip remaining steps without failing the run or
			// losing Tier A.
			sa.DroppedStepCount++
			return nil
		}
		prevStepID := 0
		if sa, ok := p.out.Sessions[normEnvSessionID]; ok {
			prevStepID = sa.PrevStepID
		}
		rawSessionID, step, err := telemetrycontract.ValidateATIFStepLine(line, prevStepID)
		if err != nil {
			p.recordLineErr(normEnvSessionID, err.Error())
			if normEnvSessionID != "" {
				sa, bErr := p.getSession(normEnvSessionID)
				if bErr != nil {
					return bErr
				}
				sa.DroppedStepCount++
			}
			return nil
		}
		sessionID := NormalizeSessionID(rawSessionID)
		sa, err := p.getSession(sessionID)
		if err != nil {
			return err
		}
		if sa.ATIFDegraded {
			sa.DroppedStepCount++
			return nil
		}
		if err := v1_8.ValidateStepJSON(step.Raw); err != nil {
			p.recordLineErr(sessionID, err.Error())
			sa.DroppedStepCount++
			return nil
		}
		// Harbor ATIF-v1.8 requires sequential step_id starting from 1.
		if step.StepID != sa.StepCount+1 {
			p.recordLineErr(sessionID, fmt.Sprintf("atif_step: step_id %d is not sequential (expected %d)", step.StepID, sa.StepCount+1))
			sa.DroppedStepCount++
			return nil
		}
		compactStep, err := compactCanonicalJSON(step.Raw)
		if err != nil {
			p.recordLineErr(sessionID, fmt.Sprintf("canonicalize step: %v", err))
			sa.DroppedStepCount++
			return nil
		}
		if sa.StepsBytes+int64(len(compactStep))+1 > p.maxATIFBytes {
			// Degrade ONLY this session to an index-only entry (atif_object: null)
			// and keep processing the run's Tier A usage_records and other sessions.
			p.closeAndRemoveStepWriter(sessionID, sa)
			sa.ATIFDegraded = true
			sa.DroppedStepCount++
			p.recordLineErr(sessionID, fmt.Sprintf("ATIF exceeds %d byte cap", p.maxATIFBytes))
			return nil
		}
		if err := p.writeStepLine(sessionID, sa, compactStep); err != nil {
			return fmt.Errorf("spool ATIF step: %w", err)
		}
		p.spoolBytesWritten.Add(int64(len(compactStep)) + 1)
		sa.StepsBytes += int64(len(compactStep)) + 1
		sa.StepCount++
		sa.PrevStepID = step.StepID
		if step.Metrics != nil {
			if step.Metrics.PromptTokens != nil {
				sa.PromptSum += *step.Metrics.PromptTokens
			}
			if step.Metrics.CompletionTokens != nil {
				sa.CompSum += *step.Metrics.CompletionTokens
			}
			if step.Metrics.CachedTokens != nil {
				sa.CachedSum += *step.Metrics.CachedTokens
			}
			if step.Metrics.CostUSD != nil {
				sa.CostSum += *step.Metrics.CostUSD
				sa.HasCost = true
			}
		}

	case "atif_v2_step":
		if p.atifSchemaVersion != telemetrycontract.ATIFSchemaVersionV20 {
			return protocolErr(fmt.Errorf("protocol error: unexpected atif_v2_step line %d under %s", p.linesSeen, p.atifSchemaVersion))
		}
		if sa, ok := p.out.Sessions[normEnvSessionID]; ok && sa.ATIFDegraded {
			sa.DroppedStepCount++
			return nil
		}
		prevStepID := 0
		if sa, ok := p.out.Sessions[normEnvSessionID]; ok {
			prevStepID = sa.PrevStepID
		}
		stepLine, err := telemetrycontract.ValidateATIFV2StepLine(line, prevStepID)
		if err != nil {
			p.recordLineErr(normEnvSessionID, err.Error())
			if normEnvSessionID != "" {
				sa, bErr := p.getSession(normEnvSessionID)
				if bErr != nil {
					return bErr
				}
				sa.DroppedStepCount++
			}
			return nil
		}
		sessionID := NormalizeSessionID(stepLine.SessionID)
		sa, err := p.getSession(sessionID)
		if err != nil {
			return err
		}
		if sa.ATIFDegraded {
			sa.DroppedStepCount++
			return nil
		}
		step := stepLine.Step
		if step.StepID != sa.StepCount+1 {
			p.recordLineErr(sessionID, fmt.Sprintf("atif_v2_step: step_id %d is not sequential (expected %d)", step.StepID, sa.StepCount+1))
			sa.DroppedStepCount++
			return nil
		}
		compactStep, err := compactCanonicalJSON(stepLine.RawStep)
		if err != nil {
			p.recordLineErr(sessionID, fmt.Sprintf("canonicalize v2 step: %v", err))
			sa.DroppedStepCount++
			return nil
		}
		if sa.StepsBytes+int64(len(compactStep))+1 > p.maxATIFBytes {
			p.closeAndRemoveStepWriter(sessionID, sa)
			sa.ATIFDegraded = true
			sa.DroppedStepCount++
			p.recordLineErr(sessionID, fmt.Sprintf("ATIF exceeds %d byte cap", p.maxATIFBytes))
			return nil
		}
		if err := p.writeStepLine(sessionID, sa, compactStep); err != nil {
			return fmt.Errorf("spool ATIF v2 step: %w", err)
		}
		p.spoolBytesWritten.Add(int64(len(compactStep)) + 1)
		sa.StepsBytes += int64(len(compactStep)) + 1
		sa.StepCount++
		sa.PrevStepID = step.StepID
		if sa.TrajectoryID == "" {
			sa.TrajectoryID = stepLine.TrajectoryID
		}
		if step.StartTime != nil && *step.StartTime != "" {
			if sa.FirstStartTime == "" {
				sa.FirstStartTime = *step.StartTime
			}
			sa.LastEndTime = *step.StartTime
		}
		if step.EndTime != nil && *step.EndTime != "" {
			sa.LastEndTime = *step.EndTime
		}
		if step.Metrics != nil {
			if step.Source == "agent" {
				sa.LLMCallCount++
			}
			if step.Metrics.InputTokens != nil {
				sa.PromptSum += *step.Metrics.InputTokens
				sa.HasPrompt = true
			}
			if step.Metrics.OutputTokens != nil {
				sa.CompSum += *step.Metrics.OutputTokens
				sa.HasComp = true
			}
			if step.Metrics.CacheReadTokens != nil {
				sa.CachedSum += *step.Metrics.CacheReadTokens
				sa.HasCached = true
			}
			if step.Metrics.CacheWriteTokens != nil {
				sa.CacheWriteSum += *step.Metrics.CacheWriteTokens
				sa.HasCacheWrite = true
			}
			if step.Metrics.ReasoningTokens != nil {
				sa.ReasoningSum += *step.Metrics.ReasoningTokens
				sa.HasReasoning = true
			}
			if step.Metrics.CostUSD != nil {
				sa.CostSum += *step.Metrics.CostUSD
				sa.HasCost = true
			}
			if step.Metrics.DurationMS != nil {
				sa.DurationMSSum += *step.Metrics.DurationMS
				sa.HasDuration = true
			}
		}

	case "session_meta":
		if p.atifSchemaVersion == telemetrycontract.ATIFSchemaVersionV20 {
			sm2, stripped, err := telemetrycontract.ValidateSessionMetaV2Line(line, p.harness)
			p.out.StrippedDims += stripped
			if err != nil {
				return protocolErr(fmt.Errorf("protocol error: invalid session_meta_v2 on line %d: %w", p.linesSeen, err))
			}
			sm2.SessionID = NormalizeSessionID(sm2.SessionID)
			if sm2.ParentSessionID != nil {
				normParent := NormalizeSessionID(*sm2.ParentSessionID)
				sm2.ParentSessionID = &normParent
			}
			sa, err := p.getSession(sm2.SessionID)
			if err != nil {
				return err
			}
			ver := ""
			if sm2.Agent.Version != nil {
				ver = *sm2.Agent.Version
			}
			modelName := ""
			if sm2.Agent.Model != nil && sm2.Agent.Model.Name != nil {
				modelName = *sm2.Agent.Model.Name
			}
			metaBytes := int64(len(sm2.NativeRelativePath) + len(sm2.TrajectoryID) + len(sm2.Agent.Name) + len(ver) + len(modelName))
			if sm2.ParentSessionID != nil {
				metaBytes += int64(len(*sm2.ParentSessionID))
			}
			if len(sm2.Environments) > 0 {
				if eb, mErr := json.Marshal(sm2.Environments); mErr == nil {
					metaBytes += int64(len(eb))
				}
			}
			if err := p.chargeMemory(metaBytes); err != nil {
				return err
			}
			cnt, firstErr := extractStatsParseError(sm2.Stats)
			sm2.Stats = nil
			sa.MetaV2 = sm2
			sa.TrajectoryID = sm2.TrajectoryID
			sa.Meta = telemetrycontract.SessionMeta{
				SessionID:          sm2.SessionID,
				NativeRelativePath: sm2.NativeRelativePath,
				Agent: telemetrycontract.ATIFAgent{
					Name:      sm2.Agent.Name,
					Version:   ver,
					ModelName: modelName,
				},
				IsSubagent:      sm2.IsSubagent,
				ParentSessionID: sm2.ParentSessionID,
			}
			sa.HasMeta = true
			if cnt > 0 {
				if err := p.addSessionErrorsBudgeted(sm2.SessionID, cnt, firstErr); err != nil {
					return err
				}
			}
			break
		}
		sm, stripped, err := telemetrycontract.ValidateSessionMetaLine(line, p.harness)
		p.out.StrippedDims += stripped
		if err != nil {
			return protocolErr(fmt.Errorf("protocol error: invalid session_meta on line %d: %w", p.linesSeen, err))
		}
		sm.SessionID = NormalizeSessionID(sm.SessionID)
		if sm.ParentSessionID != nil {
			normParent := NormalizeSessionID(*sm.ParentSessionID)
			sm.ParentSessionID = &normParent
		}
		sa, err := p.getSession(sm.SessionID)
		if err != nil {
			return err
		}
		// Charge attacker-sized metadata fields to the per-run memory budget.
		metaBytes := int64(len(sm.NativeRelativePath) + len(sm.Agent.Name) + len(sm.Agent.Version) + len(sm.Agent.ModelName))
		if sm.ParentSessionID != nil {
			metaBytes += int64(len(*sm.ParentSessionID))
		}
		if len(sm.Agent.Extra) > 0 {
			if eb, mErr := json.Marshal(sm.Agent.Extra); mErr == nil {
				metaBytes += int64(len(eb))
			}
		}
		if err := p.chargeMemory(metaBytes); err != nil {
			return err
		}
		cnt, firstErr := extractStatsParseError(sm.Stats)
		// Drop opaque stats map after extracting parse_error so it cannot bloat memory.
		sm.Stats = nil
		sa.Meta = sm
		sa.HasMeta = true
		if cnt > 0 {
			if err := p.addSessionErrorsBudgeted(sm.SessionID, cnt, firstErr); err != nil {
				return err
			}
		}

	case "parsed_offsets":
		if p.sawParsedOffsets {
			return protocolErr(errors.New("protocol error: duplicate parsed_offsets line"))
		}
		var po struct {
			Offsets map[string]int64 `json:"offsets"`
		}
		if err := json.Unmarshal(line, &po); err != nil || po.Offsets == nil {
			return protocolErr(fmt.Errorf("protocol error: invalid parsed_offsets on line %d", p.linesSeen))
		}
		p.sawParsedOffsets = true

	case "state":
		if p.sawState {
			return protocolErr(errors.New("protocol error: duplicate state line"))
		}
		var st struct {
			State json.RawMessage `json:"state"`
		}
		if err := json.Unmarshal(line, &st); err != nil || len(bytes.TrimSpace(st.State)) == 0 {
			return protocolErr(fmt.Errorf("protocol error: invalid state on line %d", p.linesSeen))
		}
		if len(st.State) > MaxNormalizerStateBytes {
			return protocolErr(fmt.Errorf("protocol error: state exceeds %d bytes", MaxNormalizerStateBytes))
		}
		var stateObj map[string]any
		if err := json.Unmarshal(st.State, &stateObj); err != nil || stateObj == nil {
			return protocolErr(fmt.Errorf("protocol error: state must be a JSON object"))
		}
		p.sawState = true

	default:
		p.recordLineErr(normEnvSessionID, fmt.Sprintf("unknown output line type %q", env.Type))
	}

	return nil
}

// Finalize flushes all spool writers, records parent-computed SHA-256 digests
// and byte counts on ParsedOutput, verifies required protocol trailers, and
// returns the parsed output with unlinked spool handles kept open for read-back
// until Parser.Close is called.
func (p *Parser) Finalize() (*ParsedOutput, error) {
	if p.usageSpoolWriter != nil {
		if err := p.usageSpoolWriter.Flush(); err != nil {
			return nil, fmt.Errorf("flush usage spool: %w", err)
		}
		p.usageSpoolWriter = nil
	}
	if p.usageSpoolHW != nil {
		p.out.UsageSpoolBytes = p.usageSpoolHW.n
		p.out.UsageSpoolSHA256 = hex.EncodeToString(p.usageSpoolHW.h.Sum(nil))
	}
	if p.overflowStepWriter != nil {
		if err := p.overflowStepWriter.Flush(); err != nil {
			return nil, fmt.Errorf("flush overflow step spool: %w", err)
		}
		p.overflowStepWriter = nil
	}
	for id, w := range p.stepWriters {
		if err := w.buf.Flush(); err != nil {
			return nil, fmt.Errorf("flush step spool %s: %w", id, err)
		}
		if !w.unlinked {
			if err := w.file.Close(); err != nil {
				return nil, fmt.Errorf("close step spool %s: %w", id, err)
			}
			delete(p.stepWriters, id)
		}
	}
	p.stepWriterOrder = nil
	for _, sa := range p.out.Sessions {
		if sa.stepsHash != nil && sa.StepCount > 0 {
			sa.StepsSHA256 = hex.EncodeToString(sa.stepsHash.Sum(nil))
		}
		sa.stepsHash = nil
	}
	// Release the dedupe key set immediately so GC can reclaim its memory
	// before chunk streaming and ATIF assembly.
	p.seenDedupeKeys = nil

	if !p.sawParsedOffsets {
		return nil, protocolErr(errors.New("protocol error: missing required parsed_offsets line"))
	}
	if !p.sawState {
		return nil, protocolErr(errors.New("protocol error: missing required state line"))
	}
	return p.out, nil
}

// VerifyUsageSpool verifies the full contents of the spooled usage file against
// the parent-computed UsageSpoolBytes and UsageSpoolSHA256 and returns an open
// *os.File positioned at offset 0 (plus whether the caller must close it). Any
// size or digest mismatch returns ErrSpoolIntegrity so the caller fails closed
// before publishing any output objects.
func VerifyUsageSpool(out *ParsedOutput) (file *os.File, mustClose bool, err error) {
	if out.UsageSpoolFile != nil {
		file = out.UsageSpoolFile
	} else {
		f, oErr := os.Open(out.UsageSpoolPath)
		if oErr != nil {
			return nil, false, fmt.Errorf("open usage spool: %w", oErr)
		}
		file = f
		mustClose = true
	}
	if _, sErr := file.Seek(0, io.SeekStart); sErr != nil {
		if mustClose {
			_ = file.Close()
		}
		return nil, false, fmt.Errorf("seek usage spool: %w", sErr)
	}
	if out.UsageSpoolBytes > 0 && out.UsageSpoolSHA256 == "" {
		if mustClose {
			_ = file.Close()
		}
		return nil, false, spoolIntegrityErr(errors.New("usage spool missing expected sha256 digest"))
	}
	if out.UsageSpoolSHA256 != "" {
		h := sha256.New()
		n, cErr := io.Copy(h, file)
		if cErr != nil {
			if mustClose {
				_ = file.Close()
			}
			return nil, false, fmt.Errorf("hash usage spool: %w", cErr)
		}
		gotSHA := hex.EncodeToString(h.Sum(nil))
		if n != out.UsageSpoolBytes || !strings.EqualFold(gotSHA, out.UsageSpoolSHA256) {
			if mustClose {
				_ = file.Close()
			}
			return nil, false, spoolIntegrityErr(fmt.Errorf("usage spool integrity mismatch: got %d bytes sha256=%s, want %d bytes sha256=%s",
				n, gotSHA, out.UsageSpoolBytes, out.UsageSpoolSHA256))
		}
		if _, sErr := file.Seek(0, io.SeekStart); sErr != nil {
			if mustClose {
				_ = file.Close()
			}
			return nil, false, fmt.Errorf("rewind usage spool: %w", sErr)
		}
	}
	return file, mustClose, nil
}

// extractStatsParseError reads converter-reported native parse errors from
// session_meta.stats.parse_error = {"count": N, "first_error": "..."}
// (contract-v3 §E).
func extractStatsParseError(stats map[string]any) (int, string) {
	if stats == nil {
		return 0, ""
	}
	raw, ok := stats["parse_error"]
	if !ok || raw == nil {
		return 0, ""
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return 0, ""
	}
	var count int
	switch v := m["count"].(type) {
	case float64:
		count = int(v)
	case int:
		count = v
	case int64:
		count = int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			count = int(n)
		}
	}
	if count <= 0 {
		return 0, ""
	}
	firstErr, _ := m["first_error"].(string)
	return count, firstErr
}

// OrderSessions normalizes missing metadata defaults and returns sessions in
// deterministic order.
func OrderSessions(sessions map[string]*SessionAccum, harness, harnessVersion string) []*SessionAccum {
	list := make([]*SessionAccum, 0, len(sessions))
	for _, sa := range sessions {
		if sa.Meta.NativeRelativePath == "" {
			sa.Meta.NativeRelativePath = sa.Meta.SessionID
		}
		if sa.Meta.Agent.Name == "" {
			sa.Meta.Agent.Name = harness
		}
		if sa.Meta.Agent.Version == "" {
			if harnessVersion != "" {
				sa.Meta.Agent.Version = harnessVersion
			} else {
				sa.Meta.Agent.Version = "unknown"
			}
		}
		list = append(list, sa)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Meta.NativeRelativePath != list[j].Meta.NativeRelativePath {
			return list[i].Meta.NativeRelativePath < list[j].Meta.NativeRelativePath
		}
		if list[i].HasMeta != list[j].HasMeta {
			return list[i].HasMeta
		}
		return list[i].Meta.SessionID < list[j].Meta.SessionID
	})
	return list
}

// AssignATIFObjects computes the deterministic ATIF object path for every
// eligible ATIF-emitting session in ordered (as returned by OrderSessions).
//
// Per contract-v3 §G (ATIF session_key collisions):
//   - The first ATIF-emitting session for a given native_relative_path keeps
//     l1.SessionKey(native_relative_path) = sha256(path)[:16].
//   - Each subsequent colliding session in deterministic session order uses
//     l1.SessionKeyWithSessionID(native_relative_path, session_id) =
//     sha256(path + "\x00" + session_id)[:16].
//   - No session's ATIF is dropped for a key collision, and runs without
//     collisions produce byte-identical paths.
//
// Both pkg/trajectory/convjob (production) and VerifyConverterStream (kittest
// oracle) call this single function so ATIF assignment cannot drift.
func AssignATIFObjects(
	ordered []*SessionAccum,
	hubID, projectID, agentID, runID, parserVersion string,
	inventorySeq int,
) map[string]string {
	return AssignATIFObjectsWithFormat(
		ordered,
		hubID, projectID, agentID, runID, parserVersion,
		inventorySeq,
		telemetrycontract.ATIFFileFormatJSON,
	)
}

// AssignATIFObjectsWithFormat computes the deterministic ATIF object path for
// every eligible ATIF-emitting session in ordered using the allowlisted
// fileFormat ("json" for ATIF-v1.8, "jsonl" for ATIF-v2.0).
func AssignATIFObjectsWithFormat(
	ordered []*SessionAccum,
	hubID, projectID, agentID, runID, parserVersion string,
	inventorySeq int,
	fileFormat string,
) map[string]string {
	fmtNorm := telemetrycontract.NormalizeATIFFileFormat(fileFormat)
	atifPathByID := make(map[string]string, len(ordered))
	usedSessionKeys := make(map[string]struct{}, len(ordered))
	for _, sa := range ordered {
		if !sa.ShouldEmitATIF() {
			continue
		}
		sk := l1.SessionKey(sa.Meta.NativeRelativePath)
		if _, dupKey := usedSessionKeys[sk]; dupKey {
			sk = l1.SessionKeyWithSessionID(sa.Meta.NativeRelativePath, sa.Meta.SessionID)
		}
		usedSessionKeys[sk] = struct{}{}
		atifPathByID[sa.Meta.SessionID] = l1.ATIFObjectPath(
			hubID,
			projectID,
			agentID,
			runID,
			sk,
			parserVersion,
			inventorySeq,
			fmtNorm,
			telemetrycontract.TrajectoryContentEncodingGzip,
		)
	}
	return atifPathByID
}

// BuildAndValidateATIFToFile streams the assembled ATIF-v1.8 JSON trajectory
// directly into a deterministic gzip file on disk without holding the full
// steps slice or marshalled JSON in memory.
func BuildAndValidateATIFToFile(sa *SessionAccum, attr l1.RunAttribution, parserVersion, outPath string) error {
	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create ATIF output file: %w", err)
	}
	_, _, buildErr := BuildAndValidateATIFToHandle(sa, attr, parserVersion, outFile)
	closeErr := outFile.Close()
	if buildErr != nil {
		return buildErr
	}
	if closeErr != nil {
		return fmt.Errorf("close ATIF file: %w", closeErr)
	}
	return nil
}

// BuildAndValidateATIFToHandle streams the assembled ATIF-v1.8 JSON trajectory
// directly into dst (for example an unlinked *os.File) as deterministic gzip
// without holding the full steps slice or marshalled JSON in memory, returning
// the exact compressed byte count and SHA-256 hex digest written to dst.
func BuildAndValidateATIFToHandle(sa *SessionAccum, attr l1.RunAttribution, parserVersion string, dst io.Writer) (int64, string, error) {
	if sa.StepCount <= 0 {
		return 0, "", &ATIFValidationError{Err: errors.New("cannot build ATIF trajectory with 0 steps")}
	}
	if (sa.StepsHandle != nil || sa.overflowFile != nil) && sa.StepsBytes > 0 && sa.StepsSHA256 == "" {
		return 0, "", spoolIntegrityErr(fmt.Errorf("step spool for session %s missing expected sha256 digest", sa.Meta.SessionID))
	}

	agent := telemetrycontract.ATIFAgent{
		Name:      sa.Meta.Agent.Name,
		Version:   sa.Meta.Agent.Version,
		ModelName: sa.Meta.Agent.ModelName,
		Extra:     l1.StampATIFAgentExtra(sa.Meta.Agent.Extra, attr, parserVersion),
	}

	fm := &telemetrycontract.ATIFFinalMetrics{
		TotalPromptTokens:     sa.PromptSum,
		TotalCompletionTokens: sa.CompSum,
		TotalCachedTokens:     sa.CachedSum,
		TotalSteps:            sa.StepCount,
	}
	if sa.HasCost {
		c := sa.CostSum
		fm.TotalCostUSD = &c
	}

	// Validate the root ATIF-v1.8 envelope using a minimal placeholder step
	// (each real step was already validated against #/$defs/Step when spooled).
	envelope := telemetrycontract.ATIFTrajectory{
		SchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		SessionID:     sa.Meta.SessionID,
		Agent:         agent,
		Steps:         []json.RawMessage{json.RawMessage(`{"step_id":1,"source":"user","message":""}`)},
		FinalMetrics:  fm,
	}
	envJSON, err := json.Marshal(envelope)
	if err != nil {
		return 0, "", fmt.Errorf("marshal ATIF envelope: %w", err)
	}
	if err := v1_8.ValidateTrajectoryJSON(envJSON); err != nil {
		return 0, "", &ATIFValidationError{Err: err}
	}

	schemaJSON, err := json.Marshal(telemetrycontract.ATIFSchemaVersionV18)
	if err != nil {
		return 0, "", err
	}
	sessIDJSON, err := json.Marshal(sa.Meta.SessionID)
	if err != nil {
		return 0, "", err
	}
	agentJSON, err := json.Marshal(agent)
	if err != nil {
		return 0, "", err
	}
	fmJSON, err := json.Marshal(fm)
	if err != nil {
		return 0, "", err
	}

	var inReader io.Reader
	var closeInFile *os.File
	if sa.overflowFile != nil {
		if _, err := sa.overflowFile.Seek(0, io.SeekStart); err != nil {
			return 0, "", fmt.Errorf("seek overflow spooled steps: %w", err)
		}
		inReader = &overflowSessionReader{
			r:       bufio.NewReaderSize(sa.overflowFile, 64*1024),
			ordinal: sa.overflowOrdinal,
		}
	} else if sa.StepsHandle != nil {
		if _, err := sa.StepsHandle.Seek(0, io.SeekStart); err != nil {
			return 0, "", fmt.Errorf("seek spooled steps: %w", err)
		}
		inReader = sa.StepsHandle
	} else {
		f, err := os.Open(sa.StepsFile)
		if err != nil {
			return 0, "", fmt.Errorf("open spooled steps: %w", err)
		}
		inReader = f
		closeInFile = f
	}
	if closeInFile != nil {
		defer func() { _ = closeInFile.Close() }()
	}

	hw := &hashingWriter{w: dst, h: sha256.New()}
	bufOut := bufio.NewWriterSize(hw, 64*1024)
	gz := gzip.NewWriter(bufOut)
	gz.ModTime = time.Time{}
	gz.Name = ""
	gz.Comment = ""
	gz.Extra = nil
	gz.OS = 255

	writeStr := func(s string) error {
		_, wErr := io.WriteString(gz, s)
		return wErr
	}
	writeBytes := func(b []byte) error {
		_, wErr := gz.Write(b)
		return wErr
	}

	var writeErr error
	for _, fn := range []func() error{
		func() error { return writeStr(`{"schema_version":`) },
		func() error { return writeBytes(schemaJSON) },
		func() error { return writeStr(`,"session_id":`) },
		func() error { return writeBytes(sessIDJSON) },
		func() error { return writeStr(`,"agent":`) },
		func() error { return writeBytes(agentJSON) },
		func() error { return writeStr(`,"steps":[`) },
	} {
		if writeErr = fn(); writeErr != nil {
			break
		}
	}

	if writeErr == nil {
		cr := &countingHashReader{r: inReader, h: sha256.New()}
		scanner := bufio.NewScanner(cr)
		scanner.Buffer(make([]byte, 0, 64*1024), telemetrycontract.MaxNormalizerLineBytes+1024)
		first := true
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			if !first {
				if writeErr = writeStr(`,`); writeErr != nil {
					break
				}
			}
			first = false
			if writeErr = writeBytes(line); writeErr != nil {
				break
			}
		}
		if writeErr == nil {
			if err := scanner.Err(); err != nil {
				if errors.Is(err, bufio.ErrTooLong) && sa.StepsSHA256 != "" {
					writeErr = spoolIntegrityErr(fmt.Errorf("step spool line exceeds maximum length for session %s: %w", sa.Meta.SessionID, err))
				} else {
					writeErr = fmt.Errorf("read spooled steps: %w", err)
				}
			}
		}
		if writeErr == nil && sa.StepsSHA256 != "" {
			gotSHA := hex.EncodeToString(cr.h.Sum(nil))
			if cr.n != sa.StepsBytes || !strings.EqualFold(gotSHA, sa.StepsSHA256) {
				writeErr = spoolIntegrityErr(fmt.Errorf("step spool integrity mismatch for session %s: got %d bytes sha256=%s, want %d bytes sha256=%s",
					sa.Meta.SessionID, cr.n, gotSHA, sa.StepsBytes, sa.StepsSHA256))
			}
		}
	}

	if writeErr == nil {
		if writeErr = writeStr(`],"final_metrics":`); writeErr == nil {
			if writeErr = writeBytes(fmJSON); writeErr == nil {
				writeErr = writeStr(`}`)
			}
		}
	}

	gzCloseErr := gz.Close()
	flushErr := bufOut.Flush()
	if writeErr != nil {
		return 0, "", writeErr
	}
	if gzCloseErr != nil {
		return 0, "", fmt.Errorf("close ATIF gzip writer: %w", gzCloseErr)
	}
	if flushErr != nil {
		return 0, "", fmt.Errorf("flush ATIF buffer: %w", flushErr)
	}
	return hw.n, hex.EncodeToString(hw.h.Sum(nil)), nil
}

// BuildAndValidateATIFV2ToFile streams the assembled ATIF-v2.0 NDJSON
// trajectory directly into a deterministic gzip file (.atif.jsonl.gz) on disk
// without holding all steps in memory.
func BuildAndValidateATIFV2ToFile(sa *SessionAccum, attr l1.RunAttribution, parserVersion, outPath string) error {
	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create ATIF v2 output file: %w", err)
	}
	_, _, buildErr := BuildAndValidateATIFV2ToHandle(sa, attr, parserVersion, outFile)
	closeErr := outFile.Close()
	if buildErr != nil {
		return buildErr
	}
	if closeErr != nil {
		return fmt.Errorf("close ATIF v2 file: %w", closeErr)
	}
	return nil
}

// BuildAndValidateATIFV2ToHandle streams the assembled ATIF-v2.0 consolidated
// trajectories NDJSON document directly into dst as deterministic gzip
// (ModTime = zero, OS = 255) without holding all steps in memory:
//
//  1. Line 1: meta (schema_version: "ATIF-v2.0", document_type: "trajectories", manifest)
//  2. Line 2: trajectory (agent, environments, final_metrics, extensions["io.scion.trajectory"])
//  3. Lines 3..N: spooled step rows in ascending step_id order
//
// Validates the assembled meta and trajectory records against atifv2.ValidateRecordJSON
// before streaming and verifies step spool SHA-256 integrity identically to v1.8.
func BuildAndValidateATIFV2ToHandle(sa *SessionAccum, attr l1.RunAttribution, parserVersion string, dst io.Writer) (int64, string, error) {
	if sa.StepCount <= 0 {
		return 0, "", &ATIFValidationError{Err: errors.New("cannot build ATIF v2 trajectory with 0 steps")}
	}
	if (sa.StepsHandle != nil || sa.overflowFile != nil) && sa.StepsBytes > 0 && sa.StepsSHA256 == "" {
		return 0, "", spoolIntegrityErr(fmt.Errorf("step spool for session %s missing expected sha256 digest", sa.Meta.SessionID))
	}

	sid := sa.Meta.SessionID
	tid := sa.TrajectoryID
	if tid == "" {
		tid = sid
	}

	agent := sa.MetaV2.Agent
	if agent.Name == "" {
		agent.Name = sa.Meta.Agent.Name
	}
	if agent.Version == nil && sa.Meta.Agent.Version != "" {
		v := sa.Meta.Agent.Version
		agent.Version = &v
	}
	if agent.Model == nil && sa.Meta.Agent.ModelName != "" {
		mn := sa.Meta.Agent.ModelName
		agent.Model = &atifv2.ModelMetadata{Name: &mn}
	}

	totalSteps := sa.StepCount
	firstStepID := 1
	fm := &atifv2.FinalMetrics{
		TotalSteps: &totalSteps,
	}
	if sa.HasPrompt {
		v := sa.PromptSum
		fm.TotalInputTokens = &v
	}
	if sa.HasComp {
		v := sa.CompSum
		fm.TotalOutputTokens = &v
	}
	if sa.HasCached {
		v := sa.CachedSum
		fm.TotalCacheReadTokens = &v
	}
	if sa.HasCacheWrite {
		v := sa.CacheWriteSum
		fm.TotalCacheWriteTokens = &v
	}
	if sa.HasReasoning {
		v := sa.ReasoningSum
		fm.TotalReasoningTokens = &v
	}
	if sa.HasCost {
		v := sa.CostSum
		fm.TotalCostUSD = &v
	}
	if sa.HasDuration {
		v := sa.DurationMSSum
		fm.TotalDurationMS = &v
	}
	if sa.LLMCallCount > 0 {
		v := sa.LLMCallCount
		fm.TotalLLMCalls = &v
	}

	var startPtr, endPtr *string
	if sa.FirstStartTime != "" {
		s := sa.FirstStartTime
		startPtr = &s
	}
	if sa.LastEndTime != "" {
		e := sa.LastEndTime
		endPtr = &e
	}

	stampedExt := l1.StampATIFV2Extensions(nil, attr, parserVersion)
	traj := &atifv2.Trajectory{
		Agent:        agent,
		Environments: sa.MetaV2.Environments,
		StepCount:    &totalSteps,
		FirstStepID:  &firstStepID,
		StartTime:    startPtr,
		EndTime:      endPtr,
		FinalMetrics: fm,
		Extensions:   stampedExt,
	}
	if sa.Meta.IsSubagent && sa.Meta.ParentSessionID != nil && *sa.Meta.ParentSessionID != "" {
		parentTID := *sa.Meta.ParentSessionID
		reason := "subagent"
		traj.ParentTrajectoryID = &parentTID
		traj.ParentReason = &reason
	}

	agentName := agent.Name
	manifestAgent := &atifv2.AgentMetadataPatch{
		Name:    &agentName,
		Version: agent.Version,
		Model:   agent.Model,
	}
	sidPtr := &sid
	metaRec := &atifv2.AtifRecord{
		Type: atifv2.RecordTypeMeta,
		Meta: &atifv2.DocumentMeta{
			SchemaVersion: atifv2.SchemaVersionV20,
			DocumentType:  atifv2.DocumentTypeTrajectories,
			Manifest: &atifv2.DocumentManifest{
				Trajectories: []atifv2.ManifestTrajectoryRecord{
					{
						Type:         atifv2.RecordTypeTrajectory,
						SessionID:    sidPtr,
						TrajectoryID: tid,
						Trajectory: atifv2.ManifestTrajectory{
							Agent:        manifestAgent,
							StepCount:    &totalSteps,
							FirstStepID:  &firstStepID,
							StartTime:    startPtr,
							EndTime:      endPtr,
							FinalMetrics: fm,
						},
					},
				},
			},
		},
	}
	trajRec := &atifv2.AtifRecord{
		Type:         atifv2.RecordTypeTrajectory,
		SessionID:    sidPtr,
		TrajectoryID: &tid,
		Trajectory:   traj,
	}

	metaLine, err := atifv2.EncodeRecord(metaRec)
	if err != nil {
		return 0, "", fmt.Errorf("encode ATIF v2 meta record: %w", err)
	}
	if err := atifv2.ValidateRecordJSON(metaLine); err != nil {
		return 0, "", &ATIFValidationError{Err: fmt.Errorf("validate ATIF v2 meta record: %w", err)}
	}

	trajLine, err := atifv2.EncodeRecord(trajRec)
	if err != nil {
		return 0, "", fmt.Errorf("encode ATIF v2 trajectory record: %w", err)
	}
	if err := atifv2.ValidateRecordJSON(trajLine); err != nil {
		return 0, "", &ATIFValidationError{Err: fmt.Errorf("validate ATIF v2 trajectory record: %w", err)}
	}

	sidJSON, err := json.Marshal(sid)
	if err != nil {
		return 0, "", err
	}
	tidJSON, err := json.Marshal(tid)
	if err != nil {
		return 0, "", err
	}
	stepPrefix := append([]byte(`{"type":"step","session_id":`), sidJSON...)
	stepPrefix = append(stepPrefix, []byte(`,"trajectory_id":`)...)
	stepPrefix = append(stepPrefix, tidJSON...)
	stepPrefix = append(stepPrefix, []byte(`,"step":`)...)

	var inReader io.Reader
	var closeInFile *os.File
	if sa.overflowFile != nil {
		if _, err := sa.overflowFile.Seek(0, io.SeekStart); err != nil {
			return 0, "", fmt.Errorf("seek overflow spooled steps: %w", err)
		}
		inReader = &overflowSessionReader{
			r:       bufio.NewReaderSize(sa.overflowFile, 64*1024),
			ordinal: sa.overflowOrdinal,
		}
	} else if sa.StepsHandle != nil {
		if _, err := sa.StepsHandle.Seek(0, io.SeekStart); err != nil {
			return 0, "", fmt.Errorf("seek spooled steps: %w", err)
		}
		inReader = sa.StepsHandle
	} else {
		f, err := os.Open(sa.StepsFile)
		if err != nil {
			return 0, "", fmt.Errorf("open spooled steps: %w", err)
		}
		inReader = f
		closeInFile = f
	}
	if closeInFile != nil {
		defer func() { _ = closeInFile.Close() }()
	}

	hw := &hashingWriter{w: dst, h: sha256.New()}
	bufOut := bufio.NewWriterSize(hw, 64*1024)
	gz := gzip.NewWriter(bufOut)
	gz.ModTime = time.Time{}
	gz.Name = ""
	gz.Comment = ""
	gz.Extra = nil
	gz.OS = 255

	writeBytes := func(b []byte) error {
		_, wErr := gz.Write(b)
		return wErr
	}

	var writeErr error
	for _, chunk := range [][]byte{metaLine, {'\n'}, trajLine, {'\n'}} {
		if writeErr = writeBytes(chunk); writeErr != nil {
			break
		}
	}

	if writeErr == nil {
		cr := &countingHashReader{r: inReader, h: sha256.New()}
		scanner := bufio.NewScanner(cr)
		scanner.Buffer(make([]byte, 0, 64*1024), telemetrycontract.MaxNormalizerLineBytes+1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			if writeErr = writeBytes(stepPrefix); writeErr != nil {
				break
			}
			if writeErr = writeBytes(line); writeErr != nil {
				break
			}
			if writeErr = writeBytes([]byte("}\n")); writeErr != nil {
				break
			}
		}
		if writeErr == nil {
			if err := scanner.Err(); err != nil {
				if errors.Is(err, bufio.ErrTooLong) && sa.StepsSHA256 != "" {
					writeErr = spoolIntegrityErr(fmt.Errorf("step spool line exceeds maximum length for session %s: %w", sa.Meta.SessionID, err))
				} else {
					writeErr = fmt.Errorf("read spooled steps: %w", err)
				}
			}
		}
		if writeErr == nil && sa.StepsSHA256 != "" {
			gotSHA := hex.EncodeToString(cr.h.Sum(nil))
			if cr.n != sa.StepsBytes || !strings.EqualFold(gotSHA, sa.StepsSHA256) {
				writeErr = spoolIntegrityErr(fmt.Errorf("step spool integrity mismatch for session %s: got %d bytes sha256=%s, want %d bytes sha256=%s",
					sa.Meta.SessionID, cr.n, gotSHA, sa.StepsBytes, sa.StepsSHA256))
			}
		}
	}

	gzCloseErr := gz.Close()
	flushErr := bufOut.Flush()
	if writeErr != nil {
		return 0, "", writeErr
	}
	if gzCloseErr != nil {
		return 0, "", fmt.Errorf("close ATIF v2 gzip writer: %w", gzCloseErr)
	}
	if flushErr != nil {
		return 0, "", fmt.Errorf("flush ATIF v2 buffer: %w", flushErr)
	}
	return hw.n, hex.EncodeToString(hw.h.Sum(nil)), nil
}

func compactCanonicalJSON(raw []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// overflowSessionReader streams only the step records belonging to ordinal from
// a shared framed overflow O_TMPFILE ([uint32 ordinal][uint32 len][payload]).
type overflowSessionReader struct {
	r       *bufio.Reader
	ordinal uint32
	rem     int64
}

func (o *overflowSessionReader) Read(p []byte) (int, error) {
	for o.rem == 0 {
		var hdr [8]byte
		if _, err := io.ReadFull(o.r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			return 0, err
		}
		ord := binary.BigEndian.Uint32(hdr[0:4])
		n := int64(binary.BigEndian.Uint32(hdr[4:8]))
		if ord == o.ordinal {
			o.rem = n
			break
		}
		if _, err := io.CopyN(io.Discard, o.r, n); err != nil {
			return 0, err
		}
	}
	if int64(len(p)) > o.rem {
		p = p[:o.rem]
	}
	n, err := o.r.Read(p)
	o.rem -= int64(n)
	return n, err
}
