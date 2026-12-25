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
	"fmt"
	"strings"
	"testing"
)

func TestBoundary(t *testing.T) {
	for _, n := range []int{5, 6, 12} {
		for _, mode := range probeModes {
			for _, deny := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d_%s_deny%t", n, mode, deny), func(t *testing.T) {
					e := newProbeEnv(t)
					var rs []IncomingReply
					var parts []string
					for i, w := range strings.Fields("parsley sage rosemary basil thyme oregano dill chives tarragon coriander lavender")[:n-1] {
						label := strings.Fields("bed pots box window border deck path fence gate porch kitchen")[i]
						r := probeIncoming(fmt.Sprintf("X%d", i), "Ann", "agent_ann", w+".", n-i)
						r.ParentLabel = label
						rs = append(rs, r)
						parts = append(parts, w+" for the "+label)
					}
					rs = append(rs, probeIncoming("B1", "Bob", "agent_bob", "Mint.", 1))
					e.prov.recapTranscript = "Ann picked " + strings.Join(parts, ", ") + ". Bob picked mint for the patio."
					if err := e.s.DeliverInitialBacklog(context.Background(), rs); err != nil {
						t.Fatal(err)
					}
					started := false
					for _, it := range e.s.DrainOutboundOrdered() {
						if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindCatchupRecap {
							started = true
							if err := e.s.HandleSessionCancel(SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: e.epoch, Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "probe"}); err != nil {
								t.Fatal(err)
							}
						}
					}
					e.s.DrainOutboundOrdered()
					f := e.s.FocusedAnswerSources()
					if !started || len(f) != n || f[n-1].MessageID != "B1" {
						t.Fatalf("started=%t focus count %d", started, len(f))
					}
					if deny {
						e.s.SetAccessChecker(func(_ context.Context, id string) bool { return id != "agent_bob" })
					}
					cap, id := e.turn(mode, "play the last one", probeIntent(SpokenPlayOrdinal, -1))
					e.noSends()
					if (!deny && id != "B1") || (deny && (id != "" || cap == "")) {
						t.Errorf("played %q caption %q", id, cap)
					}
				})
			}
		}
	}
}

// A recap claimed by another tab must leave this tab with an explicit written
// limitation, never a bare cue, and must not start a second spoken recap.
func TestRecapClaimLostAskingTabCueOnlyIsNeverSilent(t *testing.T) {
	e := newProbeEnv(t)
	e.s.SetRecapClaimer(func(context.Context, []string) ([]string, func(), bool) { return nil, nil, false })
	if err := e.s.DeliverInitialBacklog(context.Background(), []IncomingReply{
		probeIncoming("A1", "Ann", "agent_ann", "Basil.", 3),
		probeIncoming("B1", "Bob", "agent_bob", "Mint.", 2),
	}); err != nil {
		t.Fatal(err)
	}
	var starts []PlaybackStartMessage
	var captions []CaptionUpdateMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		switch m := it.Message.(type) {
		case PlaybackStartMessage:
			starts = append(starts, m)
		case CaptionUpdateMessage:
			captions = append(captions, m)
		}
	}
	for _, ps := range starts {
		if ps.Kind == PlaybackKindCatchupRecap || ps.Kind == PlaybackKindReply {
			t.Fatalf("claim-lost tab started %q playback; the other tab owns the single speaker", ps.Kind)
		}
	}
	if e.prov.recapCalls != 0 {
		t.Fatalf("recap synthesis calls = %d, want 0", e.prov.recapCalls)
	}
	found := false
	for _, c := range captions {
		if c.RecapStatus == RecapStatusCountOnly && c.Text == RecapClaimedElsewhereText {
			found = true
		}
	}
	if !found {
		t.Fatalf("no count-only limitation caption (starts=%d captions=%d): cue alone is not an outcome", len(starts), len(captions))
	}
	e.noSends()
}
