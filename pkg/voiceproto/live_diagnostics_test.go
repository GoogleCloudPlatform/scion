// Copyright 2027 Google LLC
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
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag/livediagtest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// One synthetic tester, one recall turn whose provider answer fails and one
// that is rate limited: both must reach live diagnostics from the session path.
func TestLiveDiagnostics_SessionRecall(t *testing.T) {
	const (
		utterance = "tell me what the designer said about teal"
		sessionID = "vs_live_diag_sentinel"
		userID    = "user-sentinel-7777"
	)
	sink := &livediagtest.Sink{}
	flush := livediagtest.Install(t, sink)
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	sim := NewSimProvider()
	answers := 0
	sim.RegisterReadRoute(utterance, ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			answers++
			if answers == 1 {
				return SpokenResponse{}, errors.New("synthetic provider failure")
			}
			return SpokenResponse{Text: "The designer replied.", FrameCount: 2}, nil
		},
	})
	sess := NewSession(sim, NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}}), SessionConfig{
		SessionID: sessionID, UserID: userID, FeedCorrelation: true,
		Clock: func() time.Time { return now },
	})
	sess.SetRecall(&fakeRecaller{
		facts: recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: now.Add(-10 * time.Minute), QuotedText: "synthetic reply body", Heard: recall.HeardPlayed, Verified: true,
			MessageID: "99999999-9999-4999-8999-999999999999", AgentID: "88888888-8888-4888-8888-888888888888",
		}}, AsOf: now},
		allow: true,
	}, true)
	sess.SetRecallTuning(200*time.Millisecond, time.Hour, 1)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	for i, utt := range []string{"utt_one", "utt_two"} {
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: utt,
			StreamID: uint32(i + 1), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_"+utt, utterance); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: utt,
			StreamID: uint32(i + 1), Disposition: InputDispositionCommit, Reason: InputEndRelease,
		})
		var stage *ProviderStageError
		if err != nil && (!errors.As(err, &stage) || !stage.Handled) {
			t.Fatalf("HandleInputEnd: %v", err)
		}
		sess.DrainOutbound()
	}
	flush()

	totals := sink.Totals()
	for reason, n := range sess.RecallFallbackCounters() {
		if totals["recall_session/"+string(reason)] != n {
			t.Errorf("diagnostics for %s = %d, session counter = %d", reason, totals["recall_session/"+string(reason)], n)
		}
	}
	if totals["recall_session/provider_error"] < 1 || totals["recall_session/rate_limited"] != 1 {
		t.Errorf("totals = %v", totals)
	}
	livediagtest.AssertClean(t, sink.Entries(), sessionID, userID, utterance, "designer", "alpha", "utt_", "req_", "synthetic provider failure", "synthetic reply body", "99999999-9999", "88888888-8888")
}
