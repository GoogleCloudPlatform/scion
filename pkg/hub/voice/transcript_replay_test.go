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
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const transcriptDir = "../../../web/src/client/testdata/voice-turn-transcripts"

type transcriptEvent struct {
	Type        string `json:"type"`
	Utterance   string `json:"utterance"`
	Trigger     string `json:"trigger"`
	Count       int    `json:"count"`
	Disposition string `json:"disposition"`
	Reason      string `json:"reason"`
}

type transcript struct {
	Scenario string            `json:"scenario"`
	Events   []transcriptEvent `json:"events"`
}

// TestTranscriptReplay_BrowserControlSequencesYieldOneDispatchPerCommit replays
// the control traffic recorded by the browser tests against the real handler,
// pacing frames the way the browser's sender does (burst 40, 100 frames/s), and
// requires exactly one plan, one dispatch and one tool result per commit.
func TestTranscriptReplay_BrowserControlSequencesYieldOneDispatchPerCommit(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(transcriptDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no transcripts found in %s (err=%v)", transcriptDir, err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var tr transcript
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		t.Run(tr.Scenario, func(t *testing.T) {
			h := newTurnHarness(t, harnessOpts{autoTurns: true, hello: autoHello})
			streams := map[string]uint32{}
			var next uint32
			commits := 0
			sent := 0
			for _, ev := range tr.Events {
				switch ev.Type {
				case "input.start":
					next++
					streams[ev.Utterance] = next
					h.start(ev.Utterance, next)
				case "frames":
					var stream uint32
					for _, s := range streams {
						if s > stream {
							stream = s
						}
					}
					for i := 0; i < ev.Count; i++ {
						h.frame(stream, byte(stream), 960)
						sent++
						if sent > 40 {
							time.Sleep(10 * time.Millisecond)
						}
					}
				case "input.end":
					disp := voiceproto.InputDisposition(ev.Disposition)
					if disp == voiceproto.InputDispositionCommit {
						commits++
					}
					h.end(ev.Utterance, streams[ev.Utterance], disp, voiceproto.InputEndReason(ev.Reason))
				default:
					t.Fatalf("unknown event type %q", ev.Type)
				}
			}
			h.waitToolResults(commits)
			time.Sleep(100 * time.Millisecond)
			if got := len(h.toolResults()); got != commits {
				t.Fatalf("tool results = %d, want %d", got, commits)
			}
			if got := h.disp.callCount(); got != commits {
				t.Fatalf("dispatches = %d, want %d", got, commits)
			}
			if got := len(h.prov.planCalls()); got != commits {
				t.Fatalf("plans = %d, want %d", got, commits)
			}
			if got := len(h.errors()); got != 0 {
				t.Fatalf("session errors = %v, want none", h.errors())
			}
		})
	}
}
