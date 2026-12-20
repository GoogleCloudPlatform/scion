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

package stream

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// VerifyOptions configures VerifyConverterStream.
type VerifyOptions struct {
	// Harness is the canonical harness name (required).
	Harness string
	// ParserVersion is stamped onto assembled ATIF trajectories (defaults to
	// Harness + "-1").
	ParserVersion string
	// ATIFSchemaVersion selects the target ATIF schema version ("ATIF-v1.8"
	// default, or "ATIF-v2.0").
	ATIFSchemaVersion string
	// MaxSessionsPerRun caps full ATIF-emitting sessions in Parser. 0 uses
	// DefaultMaxSessionsPerRun (10,000); a negative value disables the cap
	// (used for legacy unlimited-session verification).
	MaxSessionsPerRun int
}

// VerifyResult reports the exact acceptance metrics produced by running
// converter output lines through the convert job's real Parser and ATIF
// trajectory builder.
type VerifyResult struct {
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
// atif_step, session_meta) through the convert job's real per-line acceptance
// path (Parser.ProcessLine, Finalize, OrderSessions, and
// BuildAndValidateATIFToFile) without changing production job behavior.
//
// Wrapper-owned protocol lines (parsed_offsets and state) are appended
// automatically after lines. Returns a non-nil error on any protocol error,
// budget error, or local I/O failure.
func VerifyConverterStream(lines [][]byte, opts VerifyOptions) (VerifyResult, error) {
	if opts.Harness == "" {
		return VerifyResult{}, fmt.Errorf("VerifyConverterStream: Harness is required")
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
		return VerifyResult{}, fmt.Errorf("create verify work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	stepsDir := filepath.Join(workDir, "atif-steps")
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		return VerifyResult{}, fmt.Errorf("create steps dir: %w", err)
	}
	usageSpoolPath := filepath.Join(workDir, "usage-spool.jsonl")

	parser, err := NewParser(
		opts.Harness, stepsDir, usageSpoolPath,
		DefaultMaxRunMemoryBytes, MaxATIFAccumulationBytes, maxSessions,
	)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("init output stream parser: %w", err)
	}
	defer func() { _ = parser.Close() }()
	atifVer := opts.ATIFSchemaVersion
	if atifVer == "" {
		atifVer = telemetrycontract.ATIFSchemaVersionV18
	}
	parser.SetATIFSchemaVersion(atifVer)

	for i, line := range lines {
		if err := parser.ProcessLine(line); err != nil {
			return VerifyResult{}, fmt.Errorf("line %d: %w", i, err)
		}
	}
	if err := parser.ProcessLine([]byte(`{"type":"parsed_offsets","offsets":{}}`)); err != nil {
		return VerifyResult{}, fmt.Errorf("parsed_offsets: %w", err)
	}
	if err := parser.ProcessLine([]byte(`{"type":"state","state":{}}`)); err != nil {
		return VerifyResult{}, fmt.Errorf("state: %w", err)
	}

	parsed, err := parser.Finalize()
	if err != nil {
		return VerifyResult{}, fmt.Errorf("finalize: %w", err)
	}

	res := VerifyResult{
		UsageRecordCount:     parsed.UsageRecordCount,
		SessionCount:         len(parsed.Sessions),
		DroppedLines:         parsed.DroppedLines,
		FirstDropError:       parsed.FirstDropErr,
		DuplicateUsageMerged: parsed.DuplicateUsageMerged,
	}

	attr := l1.RunAttribution{
		ProjectID:      "verify-project",
		AgentID:        "verify-agent",
		RunID:          "verify-run",
		Harness:        opts.Harness,
		HarnessVersion: "verify",
	}

	ordered := OrderSessions(parsed.Sessions, opts.Harness, "verify")
	fileFmt := telemetrycontract.ATIFFileFormatJSON
	if atifVer == telemetrycontract.ATIFSchemaVersionV20 {
		fileFmt = telemetrycontract.ATIFFileFormatJSONL
	}
	atifPathByID := AssignATIFObjectsWithFormat(ordered, "verify-hub", attr.ProjectID, attr.AgentID, attr.RunID, pv, 1, fileFmt)
	seenATIFPaths := make(map[string]string, len(atifPathByID))
	atifDir := filepath.Join(workDir, "atif-out")
	if err := os.MkdirAll(atifDir, 0o700); err != nil {
		return VerifyResult{}, fmt.Errorf("create atif dir: %w", err)
	}

	for i, sa := range ordered {
		if !sa.HasMeta {
			res.MissingMetaSessions = append(res.MissingMetaSessions, sa.Meta.SessionID)
		}
		if sa.OverSessionCap {
			// Over-cap index_only session: getSession initializes
			// ATIFDegraded=true and DroppedStepCount=1 even for compliant
			// 0-step index-only sessions. Only extra dropped steps indicate a
			// converter violation.
			if sa.DroppedStepCount > 1 {
				res.DroppedSteps += sa.DroppedStepCount - 1
			}
			continue
		}
		res.DroppedSteps += sa.DroppedStepCount
		if sa.ATIFDegraded {
			res.DegradedSessions++
		}
		if !sa.ShouldEmitATIF() {
			continue
		}
		assignedPath := atifPathByID[sa.Meta.SessionID]
		if assignedPath == "" {
			res.ATIFErrors = append(res.ATIFErrors, fmt.Sprintf("session %q: missing assigned ATIF object path", sa.Meta.SessionID))
			continue
		}
		if prevSID, dup := seenATIFPaths[assignedPath]; dup {
			res.ATIFErrors = append(res.ATIFErrors, fmt.Sprintf("session %q: duplicate ATIF object path %q (collides with %q)", sa.Meta.SessionID, assignedPath, prevSID))
			continue
		}
		seenATIFPaths[assignedPath] = sa.Meta.SessionID
		if atifVer == telemetrycontract.ATIFSchemaVersionV20 {
			outFile := filepath.Join(atifDir, fmt.Sprintf("sess-%04d.atif.jsonl.gz", i))
			if err := BuildAndValidateATIFV2ToFile(sa, attr, pv, outFile); err != nil {
				res.ATIFErrors = append(res.ATIFErrors, fmt.Sprintf("session %q: %v", sa.Meta.SessionID, err))
				continue
			}
		} else {
			outFile := filepath.Join(atifDir, fmt.Sprintf("sess-%04d.atif.json.gz", i))
			if err := BuildAndValidateATIFToFile(sa, attr, pv, outFile); err != nil {
				res.ATIFErrors = append(res.ATIFErrors, fmt.Sprintf("session %q: %v", sa.Meta.SessionID, err))
				continue
			}
		}
		res.ATIFTrajectories++
	}

	return res, nil
}
