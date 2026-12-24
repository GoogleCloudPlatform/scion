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

package voiceproto

import (
	"context"
	"testing"
)

func TestShapeOfTranscriptDeltas(t *testing.T) {
	tests := []struct {
		name   string
		deltas []string
		late   int
		want   TranscriptShape
	}{
		{"none", nil, 0, TranscriptShape{}},
		{"empty ignored", []string{"", ""}, 0, TranscriptShape{}},
		{"single", []string{"Red."}, 0, TranscriptShape{Deltas: 1}},
		{"leading spaces", []string{"Here's", " what", " said."}, 0, TranscriptShape{Deltas: 3, SpacedDeltas: 2}},
		{"whole words without spaces", []string{"Here's", "what", "said."}, 0, TranscriptShape{Deltas: 3, TightBoundaries: 2}},
		{"mid word split", []string{"Do", "ne."}, 0, TranscriptShape{Deltas: 2, TightBoundaries: 1}},
		{"sentence chunks joined by the assembler", []string{"It works.", "Ship it."}, 0, TranscriptShape{Deltas: 2}},
		{"late count above length is clamped", []string{"A", "b"}, 5, TranscriptShape{Deltas: 2, LateDeltas: 2, TightBoundaries: 1}},
		{"negative late count is clamped", []string{"A", " b"}, -3, TranscriptShape{Deltas: 2, SpacedDeltas: 1}},
		{"late deltas", []string{"A", " b", " c"}, 2, TranscriptShape{Deltas: 3, LateDeltas: 2, SpacedDeltas: 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShapeOfTranscriptDeltas(tc.deltas, tc.late); got != tc.want {
				t.Fatalf("shape = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestTranscriptShapeSink(t *testing.T) {
	// No sink or nil context: reporting is a no-op.
	//nolint:staticcheck // nil context is the case under test
	ReportTranscriptShape(nil, TranscriptShape{Deltas: 1})
	ReportTranscriptShape(context.Background(), TranscriptShape{Deltas: 1})

	var sink TranscriptShape
	ctx := WithTranscriptShapeSink(context.Background(), &sink)
	ReportTranscriptShape(ctx, TranscriptShape{Deltas: 4, TightBoundaries: 3})
	if sink.Deltas != 4 || sink.TightBoundaries != 3 {
		t.Fatalf("sink = %+v", sink)
	}
}
