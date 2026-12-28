// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package voice

import (
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// All fixtures are offline and synthetic: fixed clock, fake IDs, no I/O.

var routineT0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

func routineEv(parent string) RoutineEvidence {
	return RoutineEvidence{OwnerID: "own-1", ProjectID: "proj-1", SenderID: "agent-a", RecipientID: "agent-b", ParentRequestID: parent, ProducerVerified: true, ParentVerified: true, UrgencyChecked: true, SourceChecked: true}
}

func routineGroupFor(t *testing.T, parent, topic string) string {
	t.Helper()
	g := DeriveRoutineGroup(&RoutineProducerMeta{Routine: true, Topic: topic}, routineEv(parent))
	if g == "" {
		t.Fatalf("expected a group for parent=%q topic=%q", parent, topic)
	}
	return g
}

func rItem(id, group, parent string, min int, state voiceproto.CardPlaybackState) RoutineReplyItem {
	return RoutineReplyItem{ReplyID: id, Revision: 1, RoutineGroup: group, ParentID: parent, State: state, At: routineT0.Add(time.Duration(min) * time.Minute)}
}

func ids(e RoutineEntry) string { return strings.Join(e.ReplyIDs, ",") }

func TestRoutineGroupDerive(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	if !ValidRoutineGroup(g) || len(g) > voiceproto.MaxIdentifierLen {
		t.Fatalf("group %q not valid/bounded", g)
	}
	for _, raw := range []string{"own-1", "proj-1", "agent-a", "agent-b", "req-1", "build"} {
		if strings.Contains(g, raw) {
			t.Fatalf("group leaks raw value %q", raw)
		}
	}
	if g != routineGroupFor(t, "req-1", "build") {
		t.Fatal("derivation is not deterministic")
	}
	// Every scope dimension changes the group.
	base := RoutineProducerMeta{Routine: true, Topic: "build"}
	mut := map[string]func(*RoutineEvidence){
		"owner":     func(e *RoutineEvidence) { e.OwnerID = "own-2" },
		"project":   func(e *RoutineEvidence) { e.ProjectID = "proj-2" },
		"sender":    func(e *RoutineEvidence) { e.SenderID = "agent-x" },
		"recipient": func(e *RoutineEvidence) { e.RecipientID = "agent-y" },
		"parent":    func(e *RoutineEvidence) { e.ParentRequestID = "req-2" },
	}
	for name, f := range mut {
		ev := routineEv("req-1")
		f(&ev)
		if DeriveRoutineGroup(&base, ev) == g {
			t.Errorf("%s does not scope the group", name)
		}
	}
	if routineGroupFor(t, "req-1", "other") == g {
		t.Error("topic does not scope the group")
	}
}

func TestRoutineGroupVetoes(t *testing.T) {
	ok := &RoutineProducerMeta{Routine: true, Topic: "build"}
	cases := map[string]func(*RoutineEvidence){
		"urgent":              func(e *RoutineEvidence) { e.Urgent = true },
		"action":              func(e *RoutineEvidence) { e.ActionRequested = true },
		"input":               func(e *RoutineEvidence) { e.InputRequested = true },
		"warning":             func(e *RoutineEvidence) { e.Warning = true },
		"sensitive":           func(e *RoutineEvidence) { e.Sensitive = true },
		"sources":             func(e *RoutineEvidence) { e.SourceBearing = true },
		"remainder":           func(e *RoutineEvidence) { e.HasRemainder = true },
		"proactive":           func(e *RoutineEvidence) { e.Proactive = true },
		"conflicting":         func(e *RoutineEvidence) { e.Conflicting = true },
		"unverified":          func(e *RoutineEvidence) { e.ParentVerified = false },
		"producer unverified": func(e *RoutineEvidence) { e.ProducerVerified = false },
		"urgency unchecked":   func(e *RoutineEvidence) { e.UrgencyChecked = false },
		"source unchecked":    func(e *RoutineEvidence) { e.SourceChecked = false },
		"nothing verified": func(e *RoutineEvidence) {
			*e = RoutineEvidence{OwnerID: e.OwnerID, ProjectID: e.ProjectID, SenderID: e.SenderID, RecipientID: e.RecipientID, ParentRequestID: e.ParentRequestID}
		},
		"no parent":  func(e *RoutineEvidence) { e.ParentRequestID = "" },
		"no owner":   func(e *RoutineEvidence) { e.OwnerID = "" },
		"no project": func(e *RoutineEvidence) { e.ProjectID = "" },
		"no sender":  func(e *RoutineEvidence) { e.SenderID = "" },
		"no recip":   func(e *RoutineEvidence) { e.RecipientID = "" },
		"long id":    func(e *RoutineEvidence) { e.SenderID = strings.Repeat("a", voiceproto.MaxIdentifierLen+1) },
	}
	for name, f := range cases {
		ev := routineEv("req-1")
		f(&ev)
		if g := DeriveRoutineGroup(ok, ev); g != "" {
			t.Errorf("%s: expected no group, got %q", name, g)
		}
	}
	metas := map[string]*RoutineProducerMeta{
		"nil":          nil,
		"not opted in": {Topic: "build"},
		"empty topic":  {Routine: true},
		"blank topic":  {Routine: true, Topic: " "},
		"long topic":   {Routine: true, Topic: strings.Repeat("t", MaxRoutineTopicLen+1)},
		"bad utf8":     {Routine: true, Topic: "a\xffb"},
	}
	for name, m := range metas {
		if g := DeriveRoutineGroup(m, routineEv("req-1")); g != "" {
			t.Errorf("%s: expected no group, got %q", name, g)
		}
	}
}

// Identical text with no opt-in never groups; the contract has no text input.
func TestRoutineGroupNoTextHeuristic(t *testing.T) {
	p := []RoutineParentItem{{ID: "req-1"}}
	r := []RoutineReplyItem{
		rItem("a", "", "req-1", 1, voiceproto.CardPlaybackCompleted),
		rItem("b", "", "req-1", 2, voiceproto.CardPlaybackCompleted),
	}
	for _, e := range ProjectRoutine(p, r).Entries {
		if e.Kind != RoutineEntryIndividual {
			t.Fatalf("unmarked replies grouped: %+v", e)
		}
	}
}

func TestRoutineGroupMalformedMarkerIndividual(t *testing.T) {
	p := []RoutineParentItem{{ID: "req-1"}}
	for _, bad := range []string{"", " ", "rg_", "rg_XYZ", "client-key", routineGroupPrefix + strings.Repeat("g", 32), routineGroupPrefix + strings.Repeat("a", 33)} {
		r := []RoutineReplyItem{
			rItem("a", bad, "req-1", 1, voiceproto.CardPlaybackCompleted),
			rItem("b", bad, "req-1", 2, voiceproto.CardPlaybackCompleted),
		}
		if got := ProjectRoutine(p, r).Entries; len(got) != 2 {
			t.Errorf("marker %q grouped: %+v", bad, got)
		}
	}
}

// C5: a single eligible reply stays individual.
func TestRoutineGroupC5SingleEligibleIndividual(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1"}}, []RoutineReplyItem{rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted)})
	if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryIndividual {
		t.Fatalf("entries: %+v", pr.Entries)
	}
	if pp := pr.Parents[0]; pp.Heading || pp.ReceiptShown != 1 {
		t.Fatalf("parent: %+v", pp)
	}
}

// C17: two distinct eligible replies collapse; the receipt is not an update.
func TestRoutineGroupC17TwoDistinctCollapse(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1"}}, []RoutineReplyItem{
		rItem("b", g, "req-1", 2, voiceproto.CardPlaybackCompleted),
		rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted),
	})
	if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryGroup || ids(pr.Entries[0]) != "a,b" {
		t.Fatalf("entries: %+v", pr.Entries)
	}
	if pp := pr.Parents[0]; !pp.Heading || pp.ReceiptShown != 1 || pp.Expanded {
		t.Fatalf("parent: %+v", pp)
	}
}

func TestRoutineReplyC17ReplayIsNotDistinct(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	r := rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted)
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1"}}, []RoutineReplyItem{r, r, r})
	if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryIndividual {
		t.Fatalf("replayed single reply grouped: %+v", pr.Entries)
	}
}

func TestRoutineGroupMixedPendingSiblings(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1"}}, []RoutineReplyItem{
		rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted),
		rItem("b", g, "req-1", 2, voiceproto.CardPlaybackCompleted),
		rItem("c", g, "req-1", 3, voiceproto.CardPlaybackPending),
	})
	if len(pr.Entries) != 2 || pr.Entries[0].Kind != RoutineEntryIndividual || ids(pr.Entries[0]) != "c" || ids(pr.Entries[1]) != "a,b" {
		t.Fatalf("entries: %+v", pr.Entries)
	}
	if len(pr.Parents) != 1 || pr.Parents[0].ReceiptShown != 1 || pr.Parents[0].Heading {
		t.Fatalf("parent must be visible once, not a heading: %+v", pr.Parents)
	}
}

func TestRoutineGroupParentWarning(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1", Warning: true}}, []RoutineReplyItem{
		rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted),
		rItem("b", g, "req-1", 2, voiceproto.CardPlaybackCompleted),
	})
	if len(pr.Entries) != 2 {
		t.Fatalf("warned parent children collapsed: %+v", pr.Entries)
	}
	if pp := pr.Parents[0]; !pp.Expanded || pp.Heading || pp.ReceiptShown != 1 {
		t.Fatalf("parent: %+v", pp)
	}
}

func TestRoutineGroupSameTopicDifferentParentNeverMerged(t *testing.T) {
	g1, g2 := routineGroupFor(t, "req-1", "build"), routineGroupFor(t, "req-2", "build")
	if g1 == g2 {
		t.Fatal("same topic, different parent share a group")
	}
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1"}, {ID: "req-2"}}, []RoutineReplyItem{
		rItem("a", g1, "req-1", 1, voiceproto.CardPlaybackCompleted),
		rItem("b", g2, "req-2", 2, voiceproto.CardPlaybackCompleted),
	})
	if len(pr.Entries) != 2 {
		t.Fatalf("merged across parents: %+v", pr.Entries)
	}
	// A client forging one group across parents still cannot mix scopes into
	// the Hub's derivation, but the projection must not trust it either way:
	// the forged value is only valid in shape, so assert the Hub path above.
}

func TestRoutineGroupShrinkRestoresIndividual(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	a := rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted)
	b := rItem("b", g, "req-1", 2, voiceproto.CardPlaybackCompleted)
	p := []RoutineParentItem{{ID: "req-1"}}
	if got := ProjectRoutine(p, []RoutineReplyItem{a, b}).Entries; len(got) != 1 || got[0].Kind != RoutineEntryGroup {
		t.Fatalf("before: %+v", got)
	}
	b.Withdrawn = true // dismissal or revocation
	pr := ProjectRoutine(p, []RoutineReplyItem{a, b})
	if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryIndividual || ids(pr.Entries[0]) != "a" || pr.Parents[0].Heading {
		t.Fatalf("after shrink: %+v", pr)
	}
}

// C8/C9: grouping reads no clock; a pending item stays visible however much
// time passes (quiet hours, away, return) and collapses only once completed.
func TestRoutineGroupC8C9PendingNeverCollapses(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	p := []RoutineParentItem{{ID: "req-1"}}
	for _, st := range []voiceproto.CardPlaybackState{
		voiceproto.CardPlaybackPending, voiceproto.CardPlaybackQueued, voiceproto.CardPlaybackPlaying,
		voiceproto.CardPlaybackInterrupted, voiceproto.CardPlaybackSpeechFailed, "",
	} {
		for _, lateMin := range []int{3, 600, 60 * 24} { // quiet hours / return later
			pr := ProjectRoutine(p, []RoutineReplyItem{
				rItem("a", g, "req-1", 1, voiceproto.CardPlaybackCompleted),
				rItem("b", g, "req-1", 2, voiceproto.CardPlaybackCompleted),
				rItem("c", g, "req-1", lateMin, st),
			})
			if len(pr.Entries) != 2 {
				t.Fatalf("state %q +%dm: %+v", st, lateMin, pr.Entries)
			}
			found := false
			for _, e := range pr.Entries {
				if e.Kind == RoutineEntryIndividual && ids(e) == "c" {
					found = true
				}
			}
			if !found {
				t.Fatalf("state %q +%dm: pending item collapsed: %+v", st, lateMin, pr.Entries)
			}
		}
	}
}

// C10/C11: reply ID replay and revision are counted per ID at the latest
// revision, independent of proactive topic/digest rules.
func TestRoutineReplyC10C11ReplayAndRevision(t *testing.T) {
	g := routineGroupFor(t, "req-1", "build")
	p := []RoutineParentItem{{ID: "req-1"}}
	a1 := rItem("a", g, "req-1", 1, voiceproto.CardPlaybackPending)
	a2 := a1
	a2.Revision, a2.State = 2, voiceproto.CardPlaybackCompleted
	b := rItem("b", g, "req-1", 2, voiceproto.CardPlaybackCompleted)

	// Latest revision wins regardless of arrival order; a late stale revision
	// does not resurrect the pending state.
	for _, in := range [][]RoutineReplyItem{{a1, a2, b}, {a2, b, a1}, {a1, a1, a2, a2, b, b}} {
		pr := ProjectRoutine(p, in)
		if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryGroup || ids(pr.Entries[0]) != "a,b" {
			t.Fatalf("input %+v: %+v", in, pr.Entries)
		}
	}
	// Same topic, different reply IDs stay distinct messages.
	c := rItem("c", g, "req-1", 3, voiceproto.CardPlaybackCompleted)
	if e := ProjectRoutine(p, []RoutineReplyItem{a2, b, c}).Entries; len(e) != 1 || ids(e[0]) != "a,b,c" {
		t.Fatalf("distinct replies on one topic: %+v", e)
	}
	// Proactive items never derive a group, whatever the topic.
	ev := routineEv("req-1")
	ev.Proactive = true
	if DeriveRoutineGroup(&RoutineProducerMeta{Routine: true, Topic: "build"}, ev) != "" {
		t.Fatal("proactive completion opted in")
	}
}

func TestRoutineGroupOrderingNewestMemberFirst(t *testing.T) {
	g1, g2 := routineGroupFor(t, "req-1", "t"), routineGroupFor(t, "req-2", "t")
	pr := ProjectRoutine([]RoutineParentItem{{ID: "req-1"}, {ID: "req-2"}}, []RoutineReplyItem{
		rItem("a1", g1, "req-1", 1, voiceproto.CardPlaybackCompleted),
		rItem("a2", g1, "req-1", 10, voiceproto.CardPlaybackCompleted),
		rItem("b1", g2, "req-2", 2, voiceproto.CardPlaybackCompleted),
		rItem("b2", g2, "req-2", 3, voiceproto.CardPlaybackCompleted),
		rItem("solo", "", "req-1", 5, voiceproto.CardPlaybackCompleted),
	})
	got := []string{}
	for _, e := range pr.Entries {
		got = append(got, ids(e))
	}
	if strings.Join(got, "|") != "a1,a2|solo|b1,b2" {
		t.Fatalf("order: %v", got)
	}
}

func noGroup(t *testing.T, name string, pr RoutineProjection) {
	t.Helper()
	for _, e := range pr.Entries {
		if e.Kind == RoutineEntryGroup {
			t.Errorf("%s: collapsed %+v", name, pr)
		}
	}
}

func TestRoutineGroupConflictingParentsStayIndividual(t *testing.T) {
	g := routineGroupFor(t, "p", "build")
	a := rItem("a", g, "p", 1, voiceproto.CardPlaybackCompleted)
	b := rItem("b", g, "q", 2, voiceproto.CardPlaybackCompleted)
	ps := []RoutineParentItem{{ID: "p"}, {ID: "q"}}
	for _, in := range [][]RoutineReplyItem{{a, b}, {b, a}} {
		pr := ProjectRoutine(ps, in)
		noGroup(t, "crossParent", pr)
		if len(pr.Entries) != 2 || len(pr.Parents) != 2 {
			t.Fatalf("%+v", pr)
		}
	}
}

func TestRoutineGroupMalformedIDsNeverGroup(t *testing.T) {
	g := routineGroupFor(t, "p", "build")
	a := rItem("a", g, "p", 1, voiceproto.CardPlaybackCompleted)
	for _, id := range []string{"", " ", "\t", " x", strings.Repeat("i", voiceproto.MaxIdentifierLen+1)} {
		b := rItem(id, g, "p", 2, voiceproto.CardPlaybackCompleted)
		c := rItem(id, g, "p", 3, voiceproto.CardPlaybackCompleted)
		pr := ProjectRoutine([]RoutineParentItem{{ID: "p"}}, []RoutineReplyItem{a, b, c})
		noGroup(t, "reply id "+id, pr)
		if len(pr.Entries) != 3 {
			t.Errorf("reply id %q: %+v", id, pr.Entries)
		}
	}
	// Malformed parent IDs: no receipt, no grouping.
	for _, pid := range []string{"", " ", " p"} {
		x := rItem("x", g, pid, 1, voiceproto.CardPlaybackCompleted)
		y := rItem("y", g, pid, 2, voiceproto.CardPlaybackCompleted)
		pr := ProjectRoutine([]RoutineParentItem{{ID: pid}}, []RoutineReplyItem{x, y})
		noGroup(t, "parent id "+pid, pr)
		if len(pr.Parents) != 0 {
			t.Errorf("parent %q emitted: %+v", pid, pr.Parents)
		}
	}
}

func TestRoutineReplyEqualRevisionConflictAndWithdrawal(t *testing.T) {
	g := routineGroupFor(t, "p", "build")
	ps := []RoutineParentItem{{ID: "p"}}
	a := rItem("a", g, "p", 1, voiceproto.CardPlaybackCompleted)
	b := rItem("b", g, "p", 2, voiceproto.CardPlaybackCompleted)

	bw := b
	bw.Withdrawn = true
	for _, in := range [][]RoutineReplyItem{{a, b, bw}, {a, bw, b}, {bw, b, a}} {
		pr := ProjectRoutine(ps, in)
		noGroup(t, "withdrawn", pr)
		if len(pr.Entries) != 1 || ids(pr.Entries[0]) != "a" {
			t.Errorf("withdrawn item not excluded: %+v", pr.Entries)
		}
	}

	bp := b
	bp.State = voiceproto.CardPlaybackPending
	for _, in := range [][]RoutineReplyItem{{a, b, bp}, {a, bp, b}} {
		pr := ProjectRoutine(ps, in)
		noGroup(t, "pending conflict", pr)
		if len(pr.Entries) != 2 {
			t.Errorf("%+v", pr.Entries)
		}
	}
	// Conflict on the group marker or parent at equal revision also blocks.
	bg := b
	bg.RoutineGroup = routineGroupFor(t, "p", "other")
	for _, in := range [][]RoutineReplyItem{{a, b, bg}, {a, bg, b}} {
		noGroup(t, "marker conflict", ProjectRoutine(ps, in))
	}

	// Exact replays and a later valid revision still behave.
	pr := ProjectRoutine(ps, []RoutineReplyItem{a, a, b, b})
	if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryGroup {
		t.Errorf("exact replay: %+v", pr.Entries)
	}
	b2 := bp
	b2.Revision = 2
	b2.State = voiceproto.CardPlaybackCompleted
	pr = ProjectRoutine(ps, []RoutineReplyItem{a, bp, b2, b})
	if len(pr.Entries) != 1 || pr.Entries[0].Kind != RoutineEntryGroup {
		t.Errorf("latest revision: %+v", pr.Entries)
	}
}

func TestRoutineGroupDuplicateParentSnapshots(t *testing.T) {
	g := routineGroupFor(t, "p", "build")
	r := []RoutineReplyItem{
		rItem("a", g, "p", 1, voiceproto.CardPlaybackCompleted),
		rItem("b", g, "p", 2, voiceproto.CardPlaybackCompleted),
	}
	clean, warn := RoutineParentItem{ID: "p"}, RoutineParentItem{ID: "p", Warning: true}
	for name, ps := range map[string][]RoutineParentItem{"warn-first": {warn, clean}, "clean-first": {clean, warn}, "warn-only": {warn}} {
		pr := ProjectRoutine(ps, r)
		noGroup(t, name, pr)
		if len(pr.Parents) != 1 || !pr.Parents[0].Expanded || pr.Parents[0].Heading || pr.Parents[0].ReceiptShown != 1 {
			t.Errorf("%s: %+v", name, pr.Parents)
		}
	}
	pr := ProjectRoutine([]RoutineParentItem{clean, clean}, r)
	if len(pr.Parents) != 1 || !pr.Parents[0].Heading {
		t.Errorf("duplicate clean parent: %+v", pr.Parents)
	}
}

// Equal-latest snapshots of one reply under different parents must block
// collapse of every reply sharing the marker, in either arrival order.
func TestRoutineReplyTiedSnapshotParentConflictOrderIndependent(t *testing.T) {
	g := routineGroupFor(t, "p", "build")
	a := rItem("a", g, "p", 1, voiceproto.CardPlaybackCompleted)
	b := rItem("b", g, "p", 2, voiceproto.CardPlaybackCompleted)
	cp := rItem("c", g, "p", 3, voiceproto.CardPlaybackCompleted)
	cq := cp
	cq.ParentID = "q"
	ps := []RoutineParentItem{{ID: "p"}, {ID: "q"}}
	for name, in := range map[string][]RoutineReplyItem{"p,q": {a, b, cp, cq}, "q,p": {a, b, cq, cp}} {
		pr := ProjectRoutine(ps, in)
		noGroup(t, name, pr)
		if len(pr.Entries) != 3 {
			t.Errorf("%s: want 3 individual entries: %+v", name, pr.Entries)
		}
	}
	// A superseded older revision under another parent is not a conflict.
	old := cq
	old.Revision = 0
	pr := ProjectRoutine(ps, []RoutineReplyItem{a, b, old, cp})
	if len(pr.Entries) != 1 || ids(pr.Entries[0]) != "a,b,c" {
		t.Errorf("newer revision control: %+v", pr.Entries)
	}
}
