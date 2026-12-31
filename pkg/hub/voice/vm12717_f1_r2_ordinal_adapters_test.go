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

// Private offline F1 rehearsal R2 additions over both scripted adapters
// (overlay only; never committed): an out-of-range ordinal ends the turn as
// unavailable with no Hub read and no synthesis; a valid ordinal still binds.
// Reuses f1rEnv from vm12717_f1_rehearsal_adapters_test.go.

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// sayCounted runs one turn and reports the recall reads and adapter synthesis
// calls it caused.
func (e *f1rEnv) sayCounted(text string) (f1Result, int, int) {
	e.t.Helper()
	reads := len(e.rec.queries)
	calls, _ := e.mock.snapshot()
	r := e.say(text)
	after, _ := e.mock.snapshot()
	return r, len(e.rec.queries) - reads, after - calls
}

func TestVM12717F1R2_BothScriptedAdapters(t *testing.T) {
	setups := []struct {
		name  string
		setup func(t *testing.T, e *f1rEnv)
	}{
		{"refused_focus", func(t *testing.T, e *f1rEnv) {
			e.rec.revoked["ag_gp"] = true
			e.rec.revoked["ag_cam"] = true
			if errs := e.card(voiceproto.CardActionFocus, "A2"); len(errs) == 0 || errs[0].Code != voiceproto.ErrCodeFocusUnavailable {
				t.Fatalf("want focus_unavailable, got %+v", errs)
			}
		}},
		{"no_refusal_one_survivor", func(t *testing.T, e *f1rEnv) { e.rec.revoked["ag_gp"] = true; e.rec.revoked["ag_cam"] = true }},
		{"missing_ledger_after_reconnect", func(t *testing.T, e *f1rEnv) {
			e.s.Disconnect()
			e.s.BeginTransportConnect()
			e.hello()
			if got := e.s.FocusedAnswerSources(); len(got) != 0 {
				t.Fatalf("focus survived reconnect: %v", got)
			}
		}},
		{"already_pruned_slots", func(t *testing.T, e *f1rEnv) {
			e.rec.revoked["ag_bob"] = true
			if r := e.say("what exactly did it say"); len(r.bound) != 0 || r.verified() {
				t.Fatalf("setup ambiguous recheck: %+v", r)
			}
		}},
	}
	for _, adapter := range []string{"gemini", "openai"} {
		// HARNESS-LIMIT (openai): detail audio needs an adapter-minted
		// tool-call ID, so detail frames are asserted on gemini only. Exact
		// audio is cache-only on both adapters (requireExactCacheMiss).
		needFrames := adapter == "gemini"
		for _, s := range setups {
			for _, utt := range []string{"what exactly did the fourth one say", "tell me more about the fourth one"} {
				route := "exact"
				if utt[0] == 't' {
					route = "detail"
				}
				t.Run(adapter+"/"+s.name+"/"+route, func(t *testing.T) {
					e := newF1rEnv(t, adapter)
					s.setup(t, e)
					r, reads, calls := e.sayCounted(utt)
					if reads != 0 || len(r.bound) != 0 {
						t.Errorf("RED: out-of-range ordinal reached the Hub (%d reads, bound %v): %+v", reads, r.bound, r)
					}
					if r.verified() || len(r.quotes("A1", "A2", "B1")) != 0 || r.frames != 0 {
						t.Errorf("RED: out-of-range ordinal substituted or spoke: %+v", r)
					}
					if calls != 0 {
						t.Errorf("RED: %d adapter synthesis calls for an out-of-range ordinal (want 0)", calls)
					}
					if len(r.captions) == 0 {
						t.Errorf("no unavailable caption: %+v", r)
					}
				})
			}
		}
		for _, utt := range []string{"what exactly did the third one say", "tell me more about the third one"} {
			route := "exact"
			if utt[0] == 't' {
				route = "detail"
			}
			t.Run(adapter+"/positive_third/"+route, func(t *testing.T) {
				e := newF1rEnv(t, adapter)
				e.rec.revoked["ag_gp"] = true
				e.rec.revoked["ag_cam"] = true
				r, _, calls := e.sayCounted(utt)
				if route == "exact" {
					e.requireExactCacheMiss(r, calls, "B1")
					return
				}
				if len(r.bound) != 1 || r.bound[0] != "B1" || !r.verified() || len(r.quotes("B1")) != 1 || (needFrames && r.frames == 0) {
					t.Errorf("valid third position should quote B1: %+v", r)
				}
			})
		}
	}
}
