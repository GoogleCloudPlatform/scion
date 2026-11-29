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

package convjob

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// StreamVerifyOptions configures VerifyConverterStream.
type StreamVerifyOptions struct {
	// Harness is the canonical harness name (required).
	Harness string
	// ParserVersion is stamped onto assembled ATIF trajectories (defaults to
	// Harness + "-1").
	ParserVersion string
	// MaxSessionsPerRun caps full ATIF-emitting sessions in the convert job's
	// outputStreamParser. 0 uses DefaultMaxSessionsPerRun (10,000); a negative
	// value disables the cap (used for legacy unlimited-session verification).
	MaxSessionsPerRun int
}

// StreamVerifyResult reports the exact acceptance metrics produced by running
// converter output lines through the convert job's real outputStreamParser and
// ATIF trajectory builder.
type StreamVerifyResult struct {
	UsageRecordCount     int
	SessionCount         int
	ATIFTrajectories     int
	DroppedLines         int
	FirstDropError       string
	DuplicateUsageMerged int
	DroppedSteps         int
	DegradedSessions     int
	MissingMetaSessions  []string
	ATIFErrors           []string
}

// VerifyConverterStream feeds encoded converter JSONL lines (usage_record,
// atif_step, session_meta) through the convert job's REAL per-line acceptance
// path (outputStreamParser.ProcessLine, Finalize, orderSessions, and
// buildAndValidateATIFToFile) without changing production job behavior.
//
// Wrapper-owned protocol lines (parsed_offsets and state) are appended
// automatically after lines. Returns a non-nil error on any protocol error,
// budget error, or local I/O failure.
func VerifyConverterStream(lines [][]byte, opts StreamVerifyOptions) (StreamVerifyResult, error) {
	if opts.Harness == "" {
		return StreamVerifyResult{}, fmt.Errorf("VerifyConverterStream: Harness is required")
	}
	pv := opts.ParserVersion
	if pv == "" {
		pv = opts.Harness + "-1"
	}
	maxSessions := opts.MaxSessionsPerRun
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessionsPerRun
	} else if maxSessions < 0 {
		maxSessions = math.MaxInt
	}

	workDir, err := os.MkdirTemp("", "convjob-verify-*")
	if err != nil {
		return StreamVerifyResult{}, fmt.Errorf("create verify work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	stepsDir := filepath.Join(workDir, "atif-steps")
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		return StreamVerifyResult{}, fmt.Errorf("create steps dir: %w", err)
	}
	usageSpoolPath := filepath.Join(workDir, "usage-spool.jsonl")

	parser, err := newOutputStreamParser(
		opts.Harness, stepsDir, usageSpoolPath,
		DefaultMaxRunMemoryBytes, maxATIFAccumulationBytes, maxSessions,
	)
	if err != nil {
		return StreamVerifyResult{}, fmt.Errorf("init output stream parser: %w", err)
	}
	defer func() { _ = parser.Close() }()

	for i, line := range lines {
		if err := parser.ProcessLine(line); err != nil {
			return StreamVerifyResult{}, fmt.Errorf("line %d: %w", i, err)
		}
	}
	if err := parser.ProcessLine([]byte(`{"type":"parsed_offsets","offsets":{}}`)); err != nil {
		return StreamVerifyResult{}, fmt.Errorf("parsed_offsets: %w", err)
	}
	if err := parser.ProcessLine([]byte(`{"type":"state","state":{}}`)); err != nil {
		return StreamVerifyResult{}, fmt.Errorf("state: %w", err)
	}

	parsed, err := parser.Finalize()
	if err != nil {
		return StreamVerifyResult{}, fmt.Errorf("finalize: %w", err)
	}

	res := StreamVerifyResult{
		UsageRecordCount:     parsed.usageRecordCount,
		SessionCount:         len(parsed.sessions),
		DroppedLines:         parsed.droppedLines,
		FirstDropError:       parsed.firstDropErr,
		DuplicateUsageMerged: parsed.duplicateUsageMerged,
	}

	atifOutDir := filepath.Join(workDir, "atif-out")
	if err := os.MkdirAll(atifOutDir, 0o700); err != nil {
		return res, fmt.Errorf("create atif out dir: %w", err)
	}

	attr := l1.RunAttribution{
		HubID:     "verify-hub",
		ProjectID: "verify-proj",
		AgentID:   "verify-agent",
		RunID:     "verify-run",
	}

	ordered := orderSessions(parsed.sessions, opts.Harness, "verify")
	for i, sa := range ordered {
		if !sa.hasMeta {
			res.MissingMetaSessions = append(res.MissingMetaSessions, sa.meta.SessionID)
		}
		if sa.stepsFile == "" {
			// Session exceeded MaxSessionsPerRun (index-only): getSession
			// intentionally sets atifDegraded=true and droppedStepCount=1.
			// Any additional dropped steps beyond that sentinel count as errors.
			if sa.droppedStepCount > 1 {
				res.DroppedSteps += sa.droppedStepCount - 1
			}
			continue
		}
		if sa.droppedStepCount > 0 {
			res.DroppedSteps += sa.droppedStepCount
		}
		if sa.atifDegraded {
			res.DegradedSessions++
			continue
		}
		if !sa.shouldEmitATIF() {
			continue
		}
		outFile := filepath.Join(atifOutDir, fmt.Sprintf("%04d.atif.json.gz", i))
		if err := buildAndValidateATIFToFile(sa, attr, pv, outFile); err != nil {
			res.ATIFErrors = append(res.ATIFErrors, fmt.Sprintf("session %s: %v", sa.meta.SessionID, err))
			continue
		}
		res.ATIFTrajectories++
	}

	return res, nil
}
