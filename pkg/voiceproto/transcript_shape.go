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
	"unicode"
	"unicode/utf8"
)

// TranscriptShape is a strictly content-free description of how a provider
// delivered its output transcription as incremental deltas. It carries only
// counts; never transcript text, words or characters. It exists so a verifier
// rejection can be attributed to delta assembly versus provider wording
// without changing how deltas are joined.
type TranscriptShape struct {
	// Deltas is the number of non-empty transcript deltas received.
	Deltas int
	// LateDeltas is how many of them arrived after turnComplete.
	LateDeltas int
	// SpacedDeltas counts deltas that start with whitespace.
	SpacedDeltas int
	// TightBoundaries counts adjacent delta pairs where neither side has
	// whitespace at the boundary and the join does not add one (the shape that
	// glues whole-word deltas, but also the normal mid-word split).
	TightBoundaries int
}

// ShapeOfTranscriptDeltas computes the TranscriptShape of deltas, where the
// last lateDeltas entries arrived after turnComplete. Empty deltas are ignored.
func ShapeOfTranscriptDeltas(deltas []string, lateDeltas int) TranscriptShape {
	var sh TranscriptShape
	var last rune
	lateDeltas = max(0, min(lateDeltas, len(deltas)))
	for i, d := range deltas {
		if d == "" {
			continue
		}
		sh.Deltas++
		if i >= len(deltas)-lateDeltas {
			sh.LateDeltas++
		}
		first, _ := utf8.DecodeRuneInString(d)
		switch {
		case unicode.IsSpace(first):
			sh.SpacedDeltas++
		case last != 0 && !unicode.IsSpace(last) && !sentenceGlue(last, first):
			sh.TightBoundaries++
		}
		last, _ = utf8.DecodeLastRuneInString(d)
	}
	return sh
}

type transcriptShapeSinkKey struct{}

// WithTranscriptShapeSink attaches a sink that a provider may fill with the
// TranscriptShape of a synthesis call. The sink is written (if at all) before
// the synthesis call returns.
func WithTranscriptShapeSink(ctx context.Context, sink *TranscriptShape) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, transcriptShapeSinkKey{}, sink)
}

// ReportTranscriptShape stores sh in the sink attached to ctx, if any.
func ReportTranscriptShape(ctx context.Context, sh TranscriptShape) {
	if ctx == nil {
		return
	}
	if sink, ok := ctx.Value(transcriptShapeSinkKey{}).(*TranscriptShape); ok && sink != nil {
		*sink = sh
	}
}

// sentenceGlue reports whether the Gemini delta join inserts a space between
// a delta ending in last and one starting with first.
func sentenceGlue(last, first rune) bool {
	return (last == '.' || last == '!' || last == '?') && (unicode.IsLetter(first) || unicode.IsDigit(first))
}
