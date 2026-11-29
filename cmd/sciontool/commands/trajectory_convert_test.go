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
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob"
)

func TestTrajectoryConvertCmd_FlagsAndJSONSummary(t *testing.T) {
	t.Run("missing storage fails", func(t *testing.T) {
		cmd := newTrajectoryConvertCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "--storage is required") {
			t.Fatalf("err = %v, want --storage is required", err)
		}
	})

	t.Run("invalid format fails", func(t *testing.T) {
		cmd := newTrajectoryConvertCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--storage", "file:///tmp/hub-1", "--format", "yaml"})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected error for invalid --format")
		}
	})

	t.Run("empty local storage dry-run json succeeds with exit 0", func(t *testing.T) {
		root := t.TempDir()
		var out bytes.Buffer
		cmd := newTrajectoryConvertCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--storage", "file://" + filepath.Join(root, "hub-cli"),
			"--dry-run",
			"--format", "json",
			"--settle", "1h",
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		var sum convjob.Summary
		if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
			t.Fatalf("unmarshal JSON summary: %v\n%s", err, out.String())
		}
		if sum.HubID != "hub-cli" || !sum.DryRun || sum.DiscoveredRuns != 0 {
			t.Fatalf("unexpected summary: %+v", sum)
		}
	})

	t.Run("ExitError unwraps cleanly", func(t *testing.T) {
		ee := &ExitError{Code: convjob.ExitCodeParseFailed}
		var target *ExitError
		if !errors.As(ee, &target) || target.Code != 2 {
			t.Fatalf("ExitError mismatch: %+v", target)
		}
	})

	t.Run("max-address-space-mib above single-run-max-address-space-mib fails with exit 1", func(t *testing.T) {
		cmd := newTrajectoryConvertCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--storage", "file:///tmp/hub-1",
			"--max-address-space-mib", "8192",
		})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") || !strings.Contains(err.Error(), "--single-run-max-address-space-mib") {
			t.Fatalf("err = %v, want explicit --max-address-space-mib > --single-run-max-address-space-mib error", err)
		}
		var ee *ExitError
		if errors.As(err, &ee) {
			t.Fatalf("expected fatal usage error (exit 1), got ExitError{Code: %d}", ee.Code)
		}
	})

	t.Run("lowered single-run-max-address-space-mib below default converter limit fails", func(t *testing.T) {
		cmd := newTrajectoryConvertCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--storage", "file:///tmp/hub-1",
			"--single-run-max-address-space-mib", "2048",
		})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") {
			t.Fatalf("err = %v, want explicit error when single-run AS is below default converter AS", err)
		}
	})

	t.Run("matching raised address-space limits succeed in dry-run", func(t *testing.T) {
		root := t.TempDir()
		cmd := newTrajectoryConvertCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--storage", "file://" + filepath.Join(root, "hub-as"),
			"--dry-run",
			"--max-address-space-mib", "8192",
			"--single-run-max-address-space-mib", "8192",
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	})

	t.Run("text summary quotes IDs", func(t *testing.T) {
		var buf bytes.Buffer
		sum := &convjob.Summary{
			HubID:         "hub-1",
			ConvertedRuns: 1,
			Runs: []convjob.RunOutcome{{
				Status:        convjob.RunStatusConverted,
				ProjectID:     "proj\n1",
				AgentID:       "agent-1",
				RunID:         "run-1",
				Harness:       "claude",
				ParserVersion: "claude-1",
				InventorySeq:  1,
			}},
		}
		if err := writeTrajectoryConvertSummary(&buf, sum, "text"); err != nil {
			t.Fatalf("writeTrajectoryConvertSummary: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, `hub="hub-1"`) || !strings.Contains(out, `project="proj\n1"`) || !strings.Contains(out, `run="run-1"`) {
			t.Fatalf("expected quoted IDs in text summary, got:\n%s", out)
		}
	})
}
