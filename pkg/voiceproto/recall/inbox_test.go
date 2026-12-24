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

package recall

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

type goldenFile struct {
	Cases []struct {
		Name     string `json:"name"`
		Expected struct {
			GeneratedAt string   `json:"generated_at"`
			Partial     bool     `json:"partial"`
			Complete    bool     `json:"complete"`
			Total       int      `json:"total"`
			TotalCapped bool     `json:"total_capped"`
			Href        string   `json:"href"`
			Summary     []string `json:"summary"`
			Groups      []struct {
				ID     string `json:"id"`
				State  string `json:"state"`
				Count  int    `json:"count"`
				Capped bool   `json:"capped"`
			} `json:"groups"`
		} `json:"expected"`
	} `json:"cases"`
}

func loadGolden(t *testing.T) goldenFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/inbox_projection.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldenFile
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Cases) == 0 {
		t.Fatal("no golden cases")
	}
	return g
}

// The golden fixture's expected groups, rendered by this package, must produce
// the fixture's expected sentences and derived flags. (The Hub side of the same
// fixture is tested in pkg/hub, from the raw Hub body.)
func TestInboxGolden_RenderAndFlags(t *testing.T) {
	for _, c := range loadGolden(t).Cases {
		t.Run(c.Name, func(t *testing.T) {
			sum := InboxSummary{Total: c.Expected.Total, TotalCapped: c.Expected.TotalCapped, Href: InboxHref, Complete: c.Expected.Complete}
			for _, g := range c.Expected.Groups {
				sum.Groups = append(sum.Groups, InboxGroup{ID: InboxGroupID(g.ID), State: InboxGroupState(g.State), Count: g.Count, Capped: g.Capped})
			}
			got := RenderInboxSummary(&sum)
			if !slices.Equal(got, c.Expected.Summary) && (len(got) != 0 || len(c.Expected.Summary) != 0) {
				t.Fatalf("summary = %q, want %q", got, c.Expected.Summary)
			}
			if sum.Partial() != c.Expected.Partial {
				t.Fatalf("partial = %v, want %v", sum.Partial(), c.Expected.Partial)
			}
			wantClear := len(c.Expected.Summary) == 1 && c.Expected.Summary[0] == InboxClearText
			if sum.Clear() != wantClear {
				t.Fatalf("clear = %v, want %v", sum.Clear(), wantClear)
			}
		})
	}
}

func rawSeed() InboxRaw {
	ok := func(n int) InboxSource { return InboxSource{State: "ok", Count: n} }
	return InboxRaw{
		GeneratedAt: time.Date(2026, 12, 24, 22, 14, 3, 0, time.UTC),
		Total:       7,
		Sources: map[string]InboxSource{
			InboxSrcDecisions: ok(2), InboxSrcAgentSecrets: ok(0), InboxSrcAgentExecutions: ok(0),
			InboxSrcWaiting: ok(0), InboxSrcPendingSecrets: ok(0), InboxSrcChat: ok(3),
			InboxSrcReviews: {State: "ok", Count: 2, HasToAddress: true, ToAddress: 1, HasRequested: true, Requested: 1},
		},
	}
}

func TestProjectInbox_SeededScenarioAndIndependentZeroSwaps(t *testing.T) {
	sum := ProjectInbox(rawSeed())
	want := []string{"Two decisions need you.", "One review needs your response.", "You've been asked to review one item.", "Three unread conversations."}
	if got := RenderInboxSummary(&sum); !slices.Equal(got, want) {
		t.Fatalf("summary = %q", got)
	}
	if !sum.Complete || sum.Clear() || len(sum.Groups) != 8 {
		t.Fatalf("complete=%v clear=%v groups=%d", sum.Complete, sum.Clear(), len(sum.Groups))
	}
	// Swap: the Inbox goes to zero while Voice replies (not part of this data)
	// are untouched: the answer is the clear sentence and nothing else.
	zero := rawSeed()
	for k, s := range zero.Sources {
		s.Count, s.ToAddress, s.Requested = 0, 0, 0
		zero.Sources[k] = s
	}
	zero.Total = 0
	z := ProjectInbox(zero)
	if got := RenderInboxSummary(&z); !slices.Equal(got, []string{InboxClearText}) {
		t.Fatalf("zero inbox = %q", got)
	}
	// Reverse swap: Voice replies at zero changes nothing about the Inbox
	// projection, because replies are not an input to it.
	if again := ProjectInbox(rawSeed()); !reflect.DeepEqual(again, sum) {
		t.Fatal("projection is not a pure function of the Inbox data")
	}
}

func TestProjectInbox_NonOKForcesZeroAndNeverClear(t *testing.T) {
	r := rawSeed()
	r.Sources[InboxSrcChat] = InboxSource{State: "error", TimedOut: true, Count: 9, Capped: true}
	r.Sources[InboxSrcDecisions] = InboxSource{State: "unavailable", Count: 4, Capped: true}
	sum := ProjectInbox(r)
	for _, g := range sum.Groups {
		if g.State != InboxStateOK && (g.Count != 0 || g.Capped) {
			t.Fatalf("group %s carries count %d capped %v in state %s", g.ID, g.Count, g.Capped, g.State)
		}
	}
	if sum.Complete || sum.Clear() || !sum.Partial() {
		t.Fatalf("complete=%v clear=%v partial=%v", sum.Complete, sum.Clear(), sum.Partial())
	}
	// A chat timeout with everything else zero is partial, never "clear".
	z := rawSeed()
	for k, s := range z.Sources {
		s.Count, s.ToAddress, s.Requested = 0, 0, 0
		z.Sources[k] = s
	}
	z.Total = 0
	z.Sources[InboxSrcChat] = InboxSource{State: "error", TimedOut: true}
	zs := ProjectInbox(z)
	got := strings.Join(RenderInboxSummary(&zs), " ")
	if got != "I couldn't check chat. Nothing else is pending." || strings.Contains(strings.ToLower(got), "clear") {
		t.Fatalf("partial zero = %q", got)
	}
}

func TestProjectInbox_ReviewGroupsSplitAndCapsIndependent(t *testing.T) {
	r := rawSeed()
	r.Sources[InboxSrcReviews] = InboxSource{State: "ok", Count: 6, Capped: true, HasToAddress: true, ToAddress: 5, ToAddressCapped: true, HasRequested: true, Requested: 1}
	sum := ProjectInbox(r)
	var ta, rq InboxGroup
	for _, g := range sum.Groups {
		switch g.ID {
		case GroupReviewsToAddress:
			ta = g
		case GroupReviewsRequested:
			rq = g
		}
	}
	if ta.Count != 5 || !ta.Capped || rq.Count != 1 || rq.Capped {
		t.Fatalf("to_address=%+v requested=%+v: caps must not bleed across groups", ta, rq)
	}
}

func TestProjectInbox_AbsentOrNegativeSourceFails(t *testing.T) {
	r := rawSeed()
	delete(r.Sources, InboxSrcWaiting)
	r.Sources[InboxSrcChat] = InboxSource{State: "ok", Count: -1}
	r.Sources[InboxSrcReviews] = InboxSource{State: "ok", HasToAddress: true, ToAddress: 2}
	sum := ProjectInbox(r)
	state := map[InboxGroupID]InboxGroupState{}
	for _, g := range sum.Groups {
		state[g.ID] = g.State
	}
	if state[GroupAgentQuestions] != InboxStateFailed || state[GroupUnreadChat] != InboxStateFailed ||
		state[GroupReviewsRequested] != InboxStateFailed || state[GroupReviewsToAddress] != InboxStateOK {
		t.Fatalf("states = %v", state)
	}
}

// The provider payload, the closed DTOs and their JSON must expose exactly the
// allowed keys. Adding a field to any of them fails this test.
func TestInboxClosedKeySets(t *testing.T) {
	keys := func(v any) []string {
		t.Helper()
		var out []string
		rt := reflect.TypeOf(v)
		for i := 0; i < rt.NumField(); i++ {
			name := rt.Field(i).Name
			if tag, ok := rt.Field(i).Tag.Lookup("json"); ok {
				name = strings.Split(tag, ",")[0]
			}
			out = append(out, name)
		}
		sort.Strings(out)
		return out
	}
	for _, c := range []struct {
		name string
		v    any
		want []string
	}{
		{"InboxGroup", InboxGroup{}, []string{"capped", "count", "id", "state"}},
		{"InboxSummary", InboxSummary{}, []string{"Complete", "GeneratedAt", "Groups", "Href", "Total", "TotalCapped"}},
		{"InboxModelGroup", InboxModelGroup{}, []string{"capped", "count", "id", "state"}},
		{"InboxModelPayload", InboxModelPayload{}, []string{"complete", "data", "generated_at", "groups", "summary", "total", "total_capped"}},
		{"InboxSource", InboxSource{}, []string{"Capped", "Count", "HasRequested", "HasToAddress", "Requested", "RequestedCapped", "State", "TimedOut", "ToAddress", "ToAddressCapped"}},
	} {
		if got := keys(c.v); !slices.Equal(got, c.want) {
			t.Errorf("%s fields = %v, want %v", c.name, got, c.want)
		}
	}
	// The serialized provider payload (whole Facts), probed with hostile input.
	f := Facts{Status: StatusOK, Inbox: func() *InboxSummary { s := ProjectInbox(rawSeed()); return &s }()}
	raw, err := json.Marshal(f.ModelPayload())
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(raw, &top)
	var topKeys []string
	for k := range top {
		topKeys = append(topKeys, k)
	}
	sort.Strings(topKeys)
	if want := []string{"facts", "inbox", "newest_first", "status"}; !slices.Equal(topKeys, want) {
		t.Fatalf("payload top-level keys = %v, want %v", topKeys, want)
	}
	var inbox map[string]json.RawMessage
	_ = json.Unmarshal(top["inbox"], &inbox)
	var inboxKeys []string
	for k := range inbox {
		inboxKeys = append(inboxKeys, k)
	}
	sort.Strings(inboxKeys)
	if want := []string{"complete", "data", "generated_at", "groups", "summary", "total", "total_capped"}; !slices.Equal(inboxKeys, want) {
		t.Fatalf("inbox payload keys = %v, want %v", inboxKeys, want)
	}
	for _, banned := range []string{"agentids", "nextexpires", "preview", `"body"`, "href", "drafts", "dms", "mentions", "starred"} {
		if strings.Contains(strings.ToLower(string(raw)), banned) {
			t.Fatalf("payload mentions %q: %s", banned, raw)
		}
	}
}

func TestToolSchemaForKinds(t *testing.T) {
	legacy := ToolSchema()
	if !reflect.DeepEqual(legacy, ToolSchemaForKinds(LegacyKinds())) {
		t.Fatal("static ToolSchema must equal the legacy filtered schema")
	}
	enum := func(m map[string]any) []string {
		items := m["properties"].(map[string]any)["facts"].(map[string]any)["items"].(map[string]any)
		return items["properties"].(map[string]any)["kind"].(map[string]any)["enum"].([]string)
	}
	if got := enum(legacy); slices.Contains(got, "inbox") || len(got) != 4 {
		t.Fatalf("legacy enum = %v", got)
	}
	both := ToolSchemaForKinds(CanonicalKinds())
	if got := enum(both); !slices.Equal(got, []string{"replies", "sent", "agent_status", "projects", "inbox"}) {
		t.Fatalf("enum = %v", got)
	}
	only := ToolSchemaForKinds([]Kind{KindInbox})
	if got := enum(only); !slices.Equal(got, []string{"inbox"}) {
		t.Fatalf("inbox-only enum = %v", got)
	}
	facts := only["properties"].(map[string]any)["facts"].(map[string]any)
	props := facts["items"].(map[string]any)["properties"].(map[string]any)
	for _, k := range []string{"target_hint", "project_hint", "limit"} {
		if _, ok := props[k]; ok {
			t.Fatalf("inbox-only schema declares %s", k)
		}
	}
	if facts["maxItems"] != 1 {
		t.Fatalf("maxItems = %v", facts["maxItems"])
	}
}

func TestInstructionForKinds(t *testing.T) {
	if InstructionForKinds(LegacyKinds()) != Instruction {
		t.Fatal("legacy instruction changed")
	}
	if strings.Contains(Instruction, "inbox") {
		t.Fatal("legacy instruction mentions inbox")
	}
	in := InstructionForKinds([]Kind{KindInbox})
	for _, want := range []string{`"kind":"inbox"`, "Voice replies", "ask which one", "exactly"} {
		if !strings.Contains(in, want) {
			t.Errorf("inbox instruction lacks %q", want)
		}
	}
	if strings.Contains(in, "quoted_text") && strings.Contains(in, "projects") {
		t.Error("inbox-only instruction leaks legacy kind rules")
	}
	if !strings.HasPrefix(InstructionForKinds(CanonicalKinds()), Instruction) {
		t.Fatal("combined instruction must start with the legacy text")
	}
	if InstructionForKinds(nil) != "" {
		t.Fatal("no kinds, no instruction")
	}
}

func TestParseArgsForKinds_InboxIsSoloAndZeroArg(t *testing.T) {
	parse := func(js string, kinds []Kind) (ReadArgs, error) {
		var m map[string]any
		if err := json.Unmarshal([]byte(js), &m); err != nil {
			t.Fatal(err)
		}
		return ParseArgsForKinds(m, kinds)
	}
	all := CanonicalKinds()
	got, err := parse(`{"facts":[{"kind":"inbox"}]}`, all)
	if err != nil || len(got.Facts) != 1 || got.Facts[0] != (FactRequest{Kind: KindInbox}) {
		t.Fatalf("got %+v err %v", got, err)
	}
	for name, js := range map[string]string{
		"target_hint":  `{"facts":[{"kind":"inbox","target_hint":"designer"}]}`,
		"project_hint": `{"facts":[{"kind":"inbox","project_hint":"alpha"}]}`,
		"limit":        `{"facts":[{"kind":"inbox","limit":3}]}`,
		"null hint":    `{"facts":[{"kind":"inbox","target_hint":null}]}`,
		"extra field":  `{"facts":[{"kind":"inbox","preview":true}]}`,
		"extra top":    `{"facts":[{"kind":"inbox"}],"previews":3}`,
		"mixed":        `{"facts":[{"kind":"inbox"},{"kind":"replies","target_hint":"a"}]}`,
		"mixed first":  `{"facts":[{"kind":"replies","target_hint":"a"},{"kind":"inbox"}]}`,
		"two inbox":    `{"facts":[{"kind":"inbox"},{"kind":"inbox"}]}`,
	} {
		if _, err := parse(js, all); err == nil || errors.Is(err, ErrKindDisabled) {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
	// Disabled is distinct from malformed.
	if _, err := parse(`{"facts":[{"kind":"inbox"}]}`, LegacyKinds()); !errors.Is(err, ErrKindDisabled) {
		t.Fatalf("inbox with legacy-only kinds: %v", err)
	}
	if _, err := parse(`{"facts":[{"kind":"replies","target_hint":"a"}]}`, []Kind{KindInbox}); !errors.Is(err, ErrKindDisabled) {
		t.Fatalf("replies with inbox-only kinds: %v", err)
	}
	if _, err := parse(`{"facts":[{"kind":"nope"}]}`, all); err == nil || errors.Is(err, ErrKindDisabled) {
		t.Fatalf("unknown kind: %v", err)
	}
	// The legacy parser never accepts inbox.
	var m map[string]any
	_ = json.Unmarshal([]byte(`{"facts":[{"kind":"inbox"}]}`), &m)
	if _, err := ParseArgs(m); !errors.Is(err, ErrKindDisabled) {
		t.Fatalf("ParseArgs(inbox) = %v", err)
	}
}

func TestQueryValidateForKinds(t *testing.T) {
	inbox := Query{Requests: []FactRequest{{Kind: KindInbox}}}
	if err := inbox.ValidateForKinds(CanonicalKinds()); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateForKinds(LegacyKinds()); !errors.Is(err, ErrKindDisabled) {
		t.Fatalf("err = %v", err)
	}
	for name, q := range map[string]Query{
		"limit":  {Requests: []FactRequest{{Kind: KindInbox, Limit: 3}}},
		"hint":   {Requests: []FactRequest{{Kind: KindInbox, TargetHint: "x"}}},
		"mixed":  {Requests: []FactRequest{{Kind: KindInbox}, {Kind: KindProjects, Limit: 5}}},
		"empty":  {},
		"legacy": {Requests: []FactRequest{{Kind: KindReplies, Limit: 3}}},
	} {
		err := q.ValidateForKinds([]Kind{KindInbox})
		if name == "legacy" {
			if !errors.Is(err, ErrKindDisabled) {
				t.Errorf("legacy under inbox-only: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestInboxSpeechGuard(t *testing.T) {
	sum := ProjectInbox(rawSeed())
	exact := InboxSpeech(&sum)
	if !InboxSpeechGrounded(exact, &sum) || !InboxSpeechGrounded(strings.ToLower(exact), &sum) ||
		!InboxSpeechGrounded(strings.ReplaceAll(exact, "You've", "You’ve"), &sum) {
		t.Fatal("the rendered summary must pass, ignoring case and apostrophes")
	}
	for _, bad := range []string{
		"", "You're all caught up.", "Two decisions need you.", exact + " Want me to open the first one?",
		strings.Replace(exact, "Two decisions", "Three decisions", 1),
		strings.Replace(exact, "Two", "At least two", 1),
		"Seven items need you.",
	} {
		if InboxSpeechGrounded(bad, &sum) {
			t.Errorf("guard accepted %q", bad)
		}
	}
	// A partial read: the model may not claim "all caught up".
	r := rawSeed()
	for k, s := range r.Sources {
		s.Count, s.ToAddress, s.Requested = 0, 0, 0
		r.Sources[k] = s
	}
	r.Total = 0
	r.Sources[InboxSrcChat] = InboxSource{State: "error", TimedOut: true}
	p := ProjectInbox(r)
	if InboxSpeechGrounded("You're all caught up.", &p) || InboxSpeechGrounded("Your Scion Inbox is clear.", &p) {
		t.Fatal("clear claim accepted on a partial read")
	}
	if InboxSpeechGrounded("anything", nil) {
		t.Fatal("nil summary must never ground speech")
	}
}

func TestTranscriptNamesVoiceReplies(t *testing.T) {
	for _, s := range []string{"Which voice replies haven't played?", "any unplayed replies", "what haven’t I heard, the voice replies"} {
		if !TranscriptNamesVoiceReplies(s) {
			t.Errorf("%q not detected", s)
		}
	}
	for _, s := range []string{"What needs my attention?", "anything in my Scion Inbox", ""} {
		if TranscriptNamesVoiceReplies(s) {
			t.Errorf("%q wrongly detected", s)
		}
	}
}

func TestParseArgsForKinds_InboxRejectsExact(t *testing.T) {
	_, err := ParseArgsForKinds(map[string]any{"facts": []any{map[string]any{"kind": "inbox", "exact": true}}}, CanonicalKinds())
	if err == nil {
		t.Fatal("an inbox request with exact must be rejected")
	}
}
