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
	"time"
)

func TestSession_PairedAB_BuildInAtlas_SimProvider(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}

	identicalCall := ProviderToolCall{
		TargetHint:  "build",
		ProjectHint: "atlas",
		Body:        "the test passed",
	}

	runCase := func(t *testing.T, autoTurns bool, routeKey string, ev *InputEvidence) (*Session, uint64, *SimDispatcher, *memDraftSink, *SealedEvidence, string) {
		t.Helper()
		prov := NewSimProvider()
		prov.RegisterUtteranceRouteWithEvidence(routeKey, identicalCall, ev)
		disp := NewSimDispatcher(dir)
		sink := &memDraftSink{}

		var livePtr *SealedEvidence
		var capturedText string
		var capturedSnap SealedEvidence
		sess := NewSession(prov, disp, SessionConfig{
			SessionID:            "vs_sim_ab",
			Clock:                func() time.Time { return time.Date(2026, 12, 22, 17, 0, 0, 0, time.UTC) },
			EnforcePreSendGround: true,
			DraftSink:            sink,
			Directory:            dir,
			EvidenceObserver: func(_ EvidenceTurnKey, sealed *SealedEvidence) {
				livePtr = sealed
				capturedText = sealed.Text
				capturedSnap = *sealed
			},
		})
		sess.SetAutoTurnsAllowed(autoTurns)
		var caps []string
		if autoTurns {
			caps = []string{CapabilityAutoTurns}
		}
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: caps,
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u_ab", StreamID: 1, Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
		}, "req_ab", routeKey); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		if _, err := sess.AdmitCommit(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_ab", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndEOF,
		}); err != nil {
			t.Fatalf("AdmitCommit: %v", err)
		}
		sess.RunQueuedTurns(context.Background(), nil, nil)

		// Verify post-turn zeroing invariant (design §2.2): transcript text
		// must be cleared before RunCommittedTurn returns.
		if livePtr != nil && livePtr.Text != "" {
			t.Fatalf("sealed evidence Text was not zeroed after RunCommittedTurn: %q", livePtr.Text)
		}
		if livePtr == nil {
			return sess, ready.Epoch, disp, sink, nil, ""
		}
		return sess, ready.Epoch, disp, sink, &capturedSnap, capturedText
	}

	for _, autoTurns := range []bool{false, true} {
		label := "autoTurns_false"
		if autoTurns {
			label = "autoTurns_true"
		}

		t.Run("CaseA_Grounded_"+label, func(t *testing.T) {
			sess, epoch, disp, sink, snap, text := runCase(t, autoTurns, "route_a", &InputEvidence{
				Text:   "Tell Build in Atlas the test passed",
				Final:  true,
				Source: "sim",
			})
			if snap == nil || !snap.Final || text != "Tell Build in Atlas the test passed" {
				t.Fatalf("expected final grounded evidence, got snap=%+v text=%q", snap, text)
			}
			// Draft-confirm-only (amendment 1): clear grounded speech creates 1
			// draft and 0 automatic dispatches until explicit confirmation.
			if got := disp.DispatchCalls("req_ab"); got != 0 {
				t.Fatalf("speech DispatchCalls = %d, want 0 (draft-confirm-only)", got)
			}
			proposals := sink.Proposals()
			if len(proposals) != 1 || proposals[0].Target.AgentID != "build" || proposals[0].Body != "the test passed" {
				t.Fatalf("DraftSink proposals = %+v, want 1 draft to build with body 'the test passed'", proposals)
			}
			confirmIn, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
				TurnEpoch: epoch,
				RequestID: "req_ab_confirm",
				ActionID:  "act_ab_confirm",
				DraftRef: DraftRef{
					DraftID:   "draft_0001",
					SessionID: "vs_sim_ab",
					RequestID: "req_ab_confirm",
					Revision:  1,
				},
				PinnedAgentID:     proposals[0].Target.AgentID,
				PinnedFingerprint: proposals[0].Target.Fingerprint,
				Body:              proposals[0].Body,
			})
			if err != nil {
				t.Fatalf("NewDraftConfirmedSendInput: %v", err)
			}
			confirmOut, err := sess.GuardedSend(context.Background(), confirmIn)
			if err != nil {
				t.Fatalf("GuardedSend(draft_confirmed): %v", err)
			}
			if confirmOut.Kind != SendOutcomeDispatched {
				t.Fatalf("confirm outcome = %q, want dispatched", confirmOut.Kind)
			}
			dms := disp.SentDMs()
			if len(dms) != 1 || dms[0].Recipient != "build" || dms[0].Body != "the test passed" {
				t.Fatalf("SentDMs = %+v, want 1 DM to build with body 'the test passed'", dms)
			}
		})

		t.Run("CaseB_Unsupported_"+label, func(t *testing.T) {
			sess, _, disp, sink, snap, text := runCase(t, autoTurns, "route_b", &InputEvidence{
				Text:   "what a nice day",
				Final:  true,
				Source: "sim",
			})
			if snap == nil || !snap.Final || text != "what a nice day" {
				t.Fatalf("expected unrelated final evidence to reach Session, got snap=%+v text=%q", snap, text)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("unsupported speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			if len(sink.Proposals()) != 0 {
				t.Fatalf("unsupported speech created %d drafts, want 0", len(sink.Proposals()))
			}
			assertNoNameInOutboundFrames(t, sess.OutboundMessages(), "build", "atlas", "canary-zebra")
		})

		t.Run("CaseB_NoEvidence_"+label, func(t *testing.T) {
			sess, _, disp, sink, snap, _ := runCase(t, autoTurns, "route_none", nil)
			if snap != nil {
				t.Fatalf("expected nil evidence when none provided, got %+v", snap)
			}
			if got := disp.DispatchCalls("req_ab"); got != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("missing-evidence speech dispatched (calls=%d dms=%d), want 0", got, len(disp.SentDMs()))
			}
			if len(sink.Proposals()) != 0 {
				t.Fatalf("missing-evidence speech created %d drafts, want 0", len(sink.Proposals()))
			}
			assertNoNameInOutboundFrames(t, sess.OutboundMessages(), "build", "atlas", "canary-zebra")
		})
	}
}
