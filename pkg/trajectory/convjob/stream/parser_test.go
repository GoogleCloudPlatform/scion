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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// TestParser_SpoolBytesWrittenIncludesOverflowHeader verifies that
// SpoolBytesWritten counts the 8-byte framing header written for every ATIF
// step spilled to the shared overflow spool (sessions past maxUnlinkedStepFDs).
func TestParser_SpoolBytesWrittenIncludesOverflowHeader(t *testing.T) {
	dir := t.TempDir()
	stepsDir := filepath.Join(dir, "atif-steps")
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		t.Fatalf("mkdir stepsDir: %v", err)
	}
	p, err := NewParser("antigravity", stepsDir, filepath.Join(dir, "usage-spool.jsonl"), 0, 0, 0)
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Force overflow after 2 sessions regardless of host RLIMIT_NOFILE.
	p.maxUnlinkedStepFDs = 2

	var prev int64
	var directDelta int64
	var overflowDelta int64
	for i := 1; i <= 5; i++ {
		line := fmt.Sprintf(`{"type":"atif_step","session_id":"s-%03d","step":{"step_id":1,"source":"user","message":"hi","extra":{"scion":{"scion_input_channel":"unknown"}}}}`, i)
		if err := p.ProcessLine([]byte(line)); err != nil {
			t.Fatalf("ProcessLine session %d: %v", i, err)
		}
		cur := p.SpoolBytesWritten()
		delta := cur - prev
		prev = cur
		switch i {
		case 1:
			directDelta = delta
		case 3:
			overflowDelta = delta
		}
	}
	if overflowDelta != directDelta+8 {
		t.Fatalf("overflow step SpoolBytesWritten delta = %d, want directDelta(%d) + 8 = %d",
			overflowDelta, directDelta, directDelta+8)
	}
}

// TestParser_RejectsStepTypeMismatchedWithATIFVersion verifies that atif_step
// and atif_v2_step are bound to the parser's configured ATIF schema version:
//   - atif_step under ATIF-v2.0 is rejected as ErrProtocol
//   - atif_v2_step under ATIF-v1.8 is rejected as ErrProtocol
//   - mixed-version sessions (v1 then v2, and v2 then v1) fail on the
//     mismatched step line before reaching the trajectory builder.
func TestParser_RejectsStepTypeMismatchedWithATIFVersion(t *testing.T) {
	v1Step := []byte(`{"type":"atif_step","session_id":"s-mix","step":{"step_id":1,"source":"user","message":"hi","extra":{"scion":{"scion_input_channel":"unknown"}}}}`)
	v1Step2 := []byte(`{"type":"atif_step","session_id":"s-mix","step":{"step_id":2,"source":"user","message":"again","extra":{"scion":{"scion_input_channel":"unknown"}}}}`)
	v2Step := []byte(`{"type":"atif_v2_step","session_id":"s-mix","trajectory_id":"s-mix","step":{"step_id":1,"source":"user","content":[{"type":"text","text":"hi"}]}}`)
	v2Step2 := []byte(`{"type":"atif_v2_step","session_id":"s-mix","trajectory_id":"s-mix","step":{"step_id":2,"source":"user","content":[{"type":"text","text":"again"}]}}`)

	newTestParser := func(t *testing.T, atifVer string) *Parser {
		t.Helper()
		dir := t.TempDir()
		stepsDir := filepath.Join(dir, "atif-steps")
		if err := os.MkdirAll(stepsDir, 0o700); err != nil {
			t.Fatalf("mkdir stepsDir: %v", err)
		}
		p, err := NewParser("claude", stepsDir, filepath.Join(dir, "usage-spool.jsonl"), 0, 0, 0)
		if err != nil {
			t.Fatalf("NewParser: %v", err)
		}
		p.SetATIFSchemaVersion(atifVer)
		t.Cleanup(func() { _ = p.Close() })
		return p
	}

	t.Run("v1_step_under_v2", func(t *testing.T) {
		p := newTestParser(t, telemetrycontract.ATIFSchemaVersionV20)
		err := p.ProcessLine(v1Step)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("ProcessLine(atif_step under ATIF-v2.0) = %v, want ErrProtocol", err)
		}
	})

	t.Run("v2_step_under_v1", func(t *testing.T) {
		p := newTestParser(t, telemetrycontract.ATIFSchemaVersionV18)
		err := p.ProcessLine(v2Step)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("ProcessLine(atif_v2_step under ATIF-v1.8) = %v, want ErrProtocol", err)
		}
	})

	t.Run("mixed_v1_then_v2_under_v1", func(t *testing.T) {
		p := newTestParser(t, telemetrycontract.ATIFSchemaVersionV18)
		if err := p.ProcessLine(v1Step); err != nil {
			t.Fatalf("valid v1 step failed: %v", err)
		}
		err := p.ProcessLine(v2Step2)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("mixed v2 step after v1 step under ATIF-v1.8 = %v, want ErrProtocol", err)
		}
	})

	t.Run("mixed_v2_then_v1_under_v2", func(t *testing.T) {
		p := newTestParser(t, telemetrycontract.ATIFSchemaVersionV20)
		if err := p.ProcessLine(v2Step); err != nil {
			t.Fatalf("valid v2 step failed: %v", err)
		}
		err := p.ProcessLine(v1Step2)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("mixed v1 step after v2 step under ATIF-v2.0 = %v, want ErrProtocol", err)
		}
	})
}
