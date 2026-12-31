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

// Private offline F1 rehearsal R3 additions over both scripted adapters
// (overlay only; never committed): a positional follow-up with a confirmed
// speaker or project hint binds the slot at that position only when every
// hint agrees with it, and otherwise ends as unavailable with no Hub read and
// no synthesis. Reuses f1rEnv and sayCounted from the R1/R2 adapter tests.

import (
	"fmt"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// hint re-registers both scripted read routes so the model call carries the
// given hints.
func (e *f1rEnv) hint(target, project string) {
	answer := func(f recall.Facts) (voiceproto.SpokenResponse, error) {
		if len(f.Facts) == 1 {
			return voiceproto.SpokenResponse{Text: fmt.Sprintf("The %s agent said %s", f.Facts[0].Speaker, f.Facts[0].QuotedText), FrameCount: 3}, nil
		}
		return voiceproto.SpokenResponse{Text: "Not sure.", FrameCount: 3}, nil
	}
	req := recall.FactRequest{Kind: recall.KindReplies, Limit: 1, TargetHint: target, ProjectHint: project}
	exact := req
	exact.Exact = true
	e.sim.RegisterReadRoute("tell me more", voiceproto.ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{req}}, Answer: answer})
	e.sim.RegisterReadRoute("exactly", voiceproto.ReadScript{Args: recall.ReadArgs{Facts: []recall.FactRequest{exact}}, Answer: answer})
}

func f1r3AdapterUtt(exact bool, pos, qual string) string {
	if exact {
		return "what exactly did the " + pos + " one " + qual + " say"
	}
	return "tell me more about the " + pos + " one " + qual
}

func TestVM12717F1R3_HintedOrdinalBothScriptedAdapters(t *testing.T) {
	setups := map[string]func(t *testing.T, e *f1rEnv){
		"presented": func(t *testing.T, e *f1rEnv) {},
		// Ann & Cam revoked and an explicit focus on A2 refused.
		"refused_focus": func(t *testing.T, e *f1rEnv) {
			e.rec.revoked["ag_gp"] = true
			e.rec.revoked["ag_cam"] = true
			if errs := e.card(voiceproto.CardActionFocus, "A2"); len(errs) == 0 || errs[0].Code != voiceproto.ErrCodeFocusUnavailable {
				t.Fatalf("want focus_unavailable, got %+v", errs)
			}
		},
		"missing_ledger_after_reconnect": func(t *testing.T, e *f1rEnv) {
			e.s.Disconnect()
			e.s.BeginTransportConnect()
			e.hello()
			if got := e.s.FocusedAnswerSources(); len(got) != 0 {
				t.Fatalf("focus survived reconnect: %v", got)
			}
		},
		// Bob revoked, then an ambiguous recheck prunes his slot: [A1,A2,x].
		"pruned_slots": func(t *testing.T, e *f1rEnv) {
			e.rec.revoked["ag_bob"] = true
			if r := e.say("what exactly did it say"); len(r.bound) != 0 || r.verified() {
				t.Fatalf("setup ambiguous recheck: %+v", r)
			}
		},
	}
	cases := []struct {
		name, setup, target, project, pos, qual, want string // want "" = terminal
	}{
		{"third_bob", "presented", "Bob", "", "third", "from Bob", "B1"},
		{"speaker_second_cam", "presented", "Cam", "", "second", "from Cam", "A2"},
		{"project_only_second_yard", "presented", "", "yard", "second", "in yard", "A2"},
		{"unconfirmed_hint_second", "presented", "Bob", "", "second", "", "A2"},
		{"pruned_first_ann", "pruned_slots", "Ann", "", "first", "from Ann", "A1"},
		{"mismatch_second_bob", "presented", "Bob", "", "second", "from Bob", ""},
		{"mismatch_third_ann", "presented", "Ann", "", "third", "from Ann", ""},
		{"out_of_range_fourth_bob", "presented", "Bob", "", "fourth", "from Bob", ""},
		{"project_only_mismatch_garden", "presented", "", "garden", "second", "in garden", ""},
		{"missing_ledger_second_ann", "missing_ledger_after_reconnect", "Ann", "", "second", "from Ann", ""},
		{"pruned_third_bob", "pruned_slots", "Bob", "", "third", "from Bob", ""},
		{"refused_focus_third_bob_recovers", "refused_focus", "Bob", "", "third", "from Bob", "B1"},
		{"refused_focus_mismatch_second_bob", "refused_focus", "Bob", "", "second", "from Bob", ""},
	}
	for _, adapter := range []string{"gemini", "openai"} {
		// HARNESS-LIMIT (openai): detail audio needs an adapter-minted
		// tool-call ID, so detail frames are asserted on gemini only. Exact
		// audio is cache-only on both adapters (requireExactCacheMiss).
		needFrames := adapter == "gemini"
		for _, c := range cases {
			for _, exact := range []bool{true, false} {
				route := "detail"
				if exact {
					route = "exact"
				}
				t.Run(adapter+"/"+c.name+"/"+route, func(t *testing.T) {
					e := newF1rEnv(t, adapter)
					setups[c.setup](t, e)
					e.hint(c.target, c.project)
					r, reads, calls := e.sayCounted(f1r3AdapterUtt(exact, c.pos, c.qual))
					if c.want == "" {
						if reads != 0 || len(r.bound) != 0 {
							t.Errorf("RED: terminal hinted ordinal reached the Hub (%d reads, bound %v): %+v", reads, r.bound, r)
						}
						if r.verified() || len(r.quotes("A1", "A2", "B1")) != 0 || r.frames != 0 {
							t.Errorf("RED: terminal hinted ordinal substituted or spoke: %+v", r)
						}
						if calls != 0 {
							t.Errorf("RED: %d adapter synthesis calls for a terminal hinted ordinal (want 0)", calls)
						}
						if len(r.captions) == 0 {
							t.Errorf("no unavailable caption: %+v", r)
						}
						return
					}
					var others []string
					for _, id := range []string{"A1", "A2", "B1"} {
						if id != c.want {
							others = append(others, id)
						}
					}
					if exact {
						e.requireExactCacheMiss(r, calls, c.want)
					} else if len(r.bound) != 1 || r.bound[0] != c.want || !r.verified() || len(r.quotes(c.want)) != 1 || (needFrames && r.frames == 0) {
						t.Errorf("want %s bound, verified and quoted: %+v", c.want, r)
					}
					if q := r.quotes(others...); len(q) != 0 {
						t.Errorf("RED: quoted %v instead of %s: %+v", q, c.want, r)
					}
				})
			}
		}
	}
}
