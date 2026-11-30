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
	"os"
	"path/filepath"
	"testing"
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
		if i == 1 {
			directDelta = delta
		} else if i == 3 {
			overflowDelta = delta
		}
	}
	if overflowDelta != directDelta+8 {
		t.Fatalf("overflow step SpoolBytesWritten delta = %d, want directDelta(%d) + 8 = %d",
			overflowDelta, directDelta, directDelta+8)
	}
}
