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

package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestInternalTrajectoryConvert_ClaudeEndToEnd(t *testing.T) {
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "0.jsonl")
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-cli-1","version":"2.1.296","timestamp":"2026-11-28T20:00:00Z","message":{"role":"user","content":"List files"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"sess-cli-1","version":"2.1.296","timestamp":"2026-11-28T20:00:02Z","requestId":"req_01CLI","costUSD":0.0025,"message":{"id":"msg_01","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Done."}],"usage":{"input_tokens":100,"output_tokens":25,"cache_read_input_tokens":40,"cache_creation_input_tokens":10}}}`,
		"",
	}, "\n")
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   "2.1.296",
		ParserVersion:    "claude-1",
		Mode:             "metadata_only", // must be ignored
		Run: trajectoryConvertRunInfo{
			RunID:   "run-1",
			AgentID: "agent-1",
		},
		Artifacts: []trajectoryConvertArtifact{
			{
				Key:            ".claude/projects/-workspace/sess-cli-1.jsonl",
				Path:           transcriptPath,
				Kind:           "jsonl_append",
				Generation:     0,
				ParsedOffset:   0,
				EndOffset:      int64(len(transcript)),
				FileOffsetBase: 0,
			},
		},
		State: json.RawMessage(`{}`),
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal req: %v", err)
	}

	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(reqBytes))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute trajectory-convert: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) < 5 {
		t.Fatalf("expected at least 5 JSONL lines, got %d:\n%s", len(lines), stdout.String())
	}

	var (
		usageCount   int
		stepCount    int
		metaCount    int
		offsetsCount int
		stateCount   int
	)
	for i, line := range lines {
		var env struct {
			Type    string           `json:"type"`
			Offsets map[string]int64 `json:"offsets"`
			State   map[string]any   `json:"state"`
			Step    json.RawMessage  `json:"step"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		switch env.Type {
		case "usage_record":
			usageCount++
			if _, _, err := telemetrycontract.ValidateUsageRecordLine([]byte(line), "claude"); err != nil {
				t.Fatalf("line %d failed ValidateUsageRecordLine: %v\nline: %s", i, err, line)
			}
		case "atif_step":
			stepCount++
			if _, _, err := telemetrycontract.ValidateATIFStepLine([]byte(line), stepCount-1); err != nil {
				t.Fatalf("line %d failed ValidateATIFStepLine: %v\nline: %s", i, err, line)
			}
		case "session_meta":
			metaCount++
			if _, _, err := telemetrycontract.ValidateSessionMetaLine([]byte(line), "claude"); err != nil {
				t.Fatalf("line %d failed ValidateSessionMetaLine: %v\nline: %s", i, err, line)
			}
		case "parsed_offsets":
			offsetsCount++
			got := env.Offsets[".claude/projects/-workspace/sess-cli-1.jsonl"]
			if got != int64(len(transcript)) {
				t.Fatalf("parsed_offsets = %d, want %d", got, len(transcript))
			}
		case "state":
			stateCount++
			if i != len(lines)-1 {
				t.Fatalf("state must be the last line (got index %d of %d)", i, len(lines))
			}
			if len(env.State) != 0 {
				t.Fatalf("expected empty state {}, got %v", env.State)
			}
		default:
			t.Fatalf("unexpected record type %q on line %d", env.Type, i)
		}
	}

	if usageCount != 1 || stepCount != 2 || metaCount != 1 || offsetsCount != 1 || stateCount != 1 {
		t.Fatalf("unexpected counts: usage=%d step=%d meta=%d offsets=%d state=%d",
			usageCount, stepCount, metaCount, offsetsCount, stateCount)
	}
}

func TestInternalTrajectoryConvert_HiddenAndSuppressesLogging(t *testing.T) {
	cmd := newInternalTrajectoryConvertCmd()
	if !cmd.Hidden {
		t.Fatal("trajectory-convert must be Hidden")
	}
	if !isHookInvocation([]string{"internal", "trajectory-convert", "--harness", "claude"}) {
		t.Fatal("expected internal trajectory-convert to suppress startup logging")
	}
}
