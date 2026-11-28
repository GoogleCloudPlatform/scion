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

package shipper

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

type relocTestUploader func(ctx context.Context, seg Segment) (ShipResult, error)

func (f relocTestUploader) Ship(ctx context.Context, seg Segment) (ShipResult, error) {
	return f(ctx, seg)
}

// TestShipperCrossHubMovePreservesOriginHubAndUnshippedBytes verifies P6.3a R2:
// when a home moves from hub-A (run-A) to hub-B (run-B), the shipper does NOT
// rebaseline to EOF or silently drop unshipped pre-move bytes; it ships them
// to the current hub (hub-B) under run-B while preserving OriginHubID="hub-A".
func TestShipperCrossHubMovePreservesOriginHubAndUnshippedBytes(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "proj-1")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	artPath := filepath.Join(projDir, "session-1.jsonl")
	line1 := "{\"type\":\"turn\",\"n\":1}\n"
	if err := os.WriteFile(artPath, []byte(line1), 0o600); err != nil {
		t.Fatal(err)
	}

	var shippedA []Segment
	upA := relocTestUploader(func(_ context.Context, seg Segment) (ShipResult, error) {
		shippedA = append(shippedA, seg)
		return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-a-1"}, nil
	})
	sA, err := New(Config{
		HomeDir:          home,
		RunID:            "run-A",
		Harness:          "claude",
		OriginHubID:      "hub-A",
		BackfillExisting: true,
		Uploader:         upA,
	})
	if err != nil {
		t.Fatal(err)
	}
	resA, err := sA.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	if err != nil {
		t.Fatalf("RunRound on hub-A: %v", err)
	}
	if resA.SegmentsShipped != 1 || len(shippedA) != 1 || shippedA[0].OriginHubID != "hub-A" {
		t.Fatalf("hub-A round = %+v, shipped=%d", resA, len(shippedA))
	}

	// Write unshipped bytes before moving the home to hub-B.
	line2 := "{\"type\":\"turn\",\"n\":2}\n"
	f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Move home to hub-B with a new run_id (run-B).
	var shippedB []Segment
	upB := relocTestUploader(func(_ context.Context, seg Segment) (ShipResult, error) {
		shippedB = append(shippedB, seg)
		return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-b-1"}, nil
	})
	sB, err := New(Config{
		HomeDir:     home,
		RunID:       "run-B",
		Harness:     "claude",
		OriginHubID: "hub-B",
		Uploader:    upB,
	})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := sB.RunRound(context.Background(), RoundOptions{Reason: ReasonResumeCatchup})
	if err != nil {
		t.Fatalf("RunRound on hub-B: %v", err)
	}
	if resB.SegmentsShipped != 1 || len(shippedB) != 1 {
		t.Fatalf("hub-B round shipped %d segments (want 1 — unshipped pre-move bytes must not be dropped)", len(shippedB))
	}
	if shippedB[0].OriginHubID != "hub-A" {
		t.Errorf("shippedB[0].OriginHubID = %q, want hub-A", shippedB[0].OriginHubID)
	}
	if shippedB[0].ByteStart != int64(len(line1)) || shippedB[0].ByteEnd != int64(len(line1)+len(line2)) {
		t.Errorf("shippedB[0] byte range = [%d, %d), want [%d, %d)",
			shippedB[0].ByteStart, shippedB[0].ByteEnd, len(line1), len(line1)+len(line2))
	}

	st, exists, err := LoadState(home)
	if err != nil || !exists {
		t.Fatalf("LoadState: exists=%v err=%v", exists, err)
	}
	if st.OriginHubID != "hub-A" {
		t.Errorf("state.OriginHubID = %q, want hub-A preserved", st.OriginHubID)
	}
}
