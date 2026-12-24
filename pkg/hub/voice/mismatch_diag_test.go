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

package voice

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestLogSessionReplyEvent_MismatchSubreasonAndFeedbackElapsed(t *testing.T) {
	var buf bytes.Buffer
	tracker := newConnDiagTracker(slog.New(slog.NewJSONHandler(&buf, nil)), time.Now)

	tracker.LogSessionReplyEvent(voiceproto.ReplyDiagEvent{
		Stage: "reply.speech_feedback", Outcome: "ok", MessageID: "msg-opaque",
		SpeechFailedReason: "transcript_mismatch", MismatchSubreason: "spoken_symbols",
		DurationMs: 7, DurationState: "ok",
	}, "vr-1", "vt-1")
	tracker.LogSessionReplyEvent(voiceproto.ReplyDiagEvent{
		Stage: "reply.transcript_verify", Outcome: "failed", MessageID: "msg-opaque",
		SpeechFailedReason: "transcript_mismatch", MismatchSubreason: "free text must not log",
	}, "vr-1", "vt-1")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %s", len(lines), buf.String())
	}
	var a, b map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &b); err != nil {
		t.Fatal(err)
	}
	if a["stage"] != string(DiagStageReplySpeechFeedback) || a["mismatch_subreason"] != "spoken_symbols" ||
		a["stage_duration_ms"] != float64(7) || a["speech_failed_reason"] != "transcript_mismatch" {
		t.Fatalf("feedback record = %v", a)
	}
	if b["mismatch_subreason"] != "unknown" || strings.Contains(lines[1], "free text") {
		t.Fatalf("unsanitized subreason leaked: %v", b)
	}
}

func TestLogSessionReplyEvent_TranscriptShapeIsCountsOnly(t *testing.T) {
	var buf bytes.Buffer
	tracker := newConnDiagTracker(slog.New(slog.NewJSONHandler(&buf, nil)), time.Now)

	tracker.LogSessionReplyEvent(voiceproto.ReplyDiagEvent{
		Stage: "reply.transcript_verify", Outcome: "failed", MessageID: "msg-opaque",
		SpeechFailedReason: "transcript_mismatch", MismatchSubreason: "divergent",
		TranscriptShape: &voiceproto.TranscriptShape{Deltas: 5, LateDeltas: 1, SpacedDeltas: 0, TightBoundaries: 3},
	}, "vr-1", "vt-1")
	tracker.LogSessionReplyEvent(voiceproto.ReplyDiagEvent{
		Stage: "reply.transcript_verify", Outcome: "failed", MessageID: "msg-opaque",
		SpeechFailedReason: "transcript_mismatch",
	}, "vr-1", "vt-1")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %s", len(lines), buf.String())
	}
	var a, b map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &b); err != nil {
		t.Fatal(err)
	}
	if a["transcript_deltas"] != float64(5) || a["transcript_late_deltas"] != float64(1) ||
		a["transcript_spaced_deltas"] != float64(0) || a["transcript_tight_boundaries"] != float64(3) {
		t.Fatalf("shape fields = %v", a)
	}
	if _, ok := b["transcript_deltas"]; ok {
		t.Fatalf("shape fields present without a reported shape: %v", b)
	}
}
