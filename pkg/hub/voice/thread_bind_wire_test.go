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
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

// TestHandler_RecapFocusLedgerAndClaimLostLimitation drives the real Handler
// (scripted simulator provider, no live model) with two tabs on the
// scion.voice.v1.feed subprotocol (no recap.presented ACK). Focus stays empty
// at playback.start in all cases. After validated final-frame completion
// (synchronized on markRecapEntered), an unambiguous 1-item-per-group recap
// binds the focus ledger in spoken order, whereas a grouped same-sender
// multi-item recap keeps focus empty. In both cases, the tab that loses the
// recap claim stays single-speaker (no second recap, exactly one synthesis)
// and receives an explicit count-only limitation caption.
func TestHandler_RecapFocusLedgerAndClaimLostLimitation(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	mk := func(n int, id, sender, agentID, body, label string) ResolvedReply {
		return ResolvedReply{
			ReplyID: "rep_" + id, SenderAgentID: agentID,
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg_" + id, SourceKey: "message:msg_" + id, ReplyToMessageID: "q" + id, Sender: sender, SenderAgentID: agentID,
				Project: "yard", ProjectID: "pr_yard", Summary: body, ParentVerified: true, ParentLabel: label,
				SensitivityChecked: true, CreatedAt: now.Add(-time.Duration(n) * time.Minute),
			},
		}
	}

	cases := []struct {
		name           string
		replies        []ResolvedReply
		recapText      string
		wantFocusAtEOF []string
	}{
		{
			name: "distinct_senders_binds_after_validated_eof",
			replies: []ResolvedReply{
				mk(3, "1", "garden-planner", "ag_gp", "Basil for the window.", "window"),
				mk(2, "2", "deck-builder", "ag_db", "Mint for the patio.", "patio"),
				mk(1, "3", "soil-scout", "ag_ss", "Thyme for the border.", "border"),
			},
			recapText:      "The garden planner picked basil for the window, the deck builder picked mint for the patio, and the soil scout picked thyme for the border.",
			wantFocusAtEOF: []string{"msg_1", "msg_2", "msg_3"},
		},
		{
			name: "grouped_same_sender_stays_empty_after_eof",
			replies: []ResolvedReply{
				mk(3, "1", "garden-planner", "ag_gp", "Basil for the window.", "window"),
				mk(2, "2", "garden-planner", "ag_gp", "Mint for the patio.", "patio"),
				mk(1, "3", "garden-planner", "ag_gp", "Thyme for the border.", "border"),
			},
			recapText:      "The garden planner picked basil for the window, mint for the patio, and thyme for the border.",
			wantFocusAtEOF: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newRecapHubFakeDeps(tc.replies)
			deps.markRecapEntered = make(chan []string, 4)
			deps.markRecapRelease = make(chan struct{}) // hold the claim through tab 2's connect
			defer close(deps.markRecapRelease)

			prov := newRecapMockProvider(tc.recapText)
			var mu sync.Mutex
			var sessions []*voiceproto.Session
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeSimulator
			cfg.Clock = func() time.Time { return now }
			cfg.SessionFactory = func(_ string, scfg voiceproto.SessionConfig) *voiceproto.Session {
				s := voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), scfg)
				mu.Lock()
				sessions = append(sessions, s)
				mu.Unlock()
				return s
			}
			h := NewHandler(deps, cfg)
			h.replyRenderer = replyrender.NewRenderer(replyrender.Config{
				Generator: &replyrender.FakeGenerator{Response: tc.recapText},
			})
			srv := httptest.NewServer(h)
			defer srv.Close()

			conn1, reader1, ready1 := dialCatchupRecapWS(t, srv.URL)
			defer func() { _ = conn1.Close() }()
			var recapPB voiceproto.PlaybackStartMessage
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && recapPB.PlaybackID == ""; {
				if ev, ok := reader1.next(200 * time.Millisecond); ok {
					if pb, ok := ev.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindCatchupRecap {
						recapPB = pb
					}
				}
			}
			if recapPB.PlaybackID == "" {
				t.Fatal("tab 1 did not start the recap")
			}

			mu.Lock()
			tab1 := sessions[0]
			mu.Unlock()
			if got := tab1.FocusedAnswerSources(); len(got) != 0 {
				t.Fatalf("tab 1 focus ledger at playback.start = %+v, want empty before validated completion", got)
			}

			// Complete tab 1's playback so HandlePlaybackAck processes validated
			// final-frame completion and enters the (blocked) durable write while
			// still holding the claim, then check focus and connect tab 2.
			ack, _ := voiceproto.MarshalMessage(voiceproto.PlaybackAckMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready1.Epoch,
				PlaybackID: recapPB.PlaybackID, Generation: recapPB.Generation,
				Seq: int64(recapPB.TotalFrames - 1), Status: voiceproto.PlaybackAckCompleted,
			})
			if err := conn1.WriteMessage(1, ack); err != nil {
				t.Fatal(err)
			}
			select {
			case <-deps.markRecapEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("tab 1 never reached the durable recap write")
			}

			got := tab1.FocusedAnswerSources()
			if len(got) != len(tc.wantFocusAtEOF) {
				t.Fatalf("tab 1 focus ledger after EOF = %+v, want %v", got, tc.wantFocusAtEOF)
			}
			for i, wantID := range tc.wantFocusAtEOF {
				if got[i].MessageID != wantID {
					t.Fatalf("tab 1 focus ledger[%d] = %q, want %q (full=%+v)", i, got[i].MessageID, wantID, got)
				}
			}

			conn2, reader2, _ := dialCatchupRecapWS(t, srv.URL)
			defer func() { _ = conn2.Close() }()
			var limitation, recap bool
			for until := time.Now().Add(600 * time.Millisecond); time.Now().Before(until); {
				ev, ok := reader2.next(50 * time.Millisecond)
				if !ok {
					continue
				}
				switch m := ev.msg.(type) {
				case voiceproto.PlaybackStartMessage:
					if m.Kind == voiceproto.PlaybackKindCatchupRecap {
						recap = true
					}
				case voiceproto.CaptionUpdateMessage:
					if strings.Contains(m.Text, "Another window is already reading your catch-up recap") && m.RecapStatus == voiceproto.RecapStatusCountOnly {
						limitation = true
					}
				}
			}
			if recap {
				t.Fatal("tab 2 started a second recap while tab 1 holds the claim")
			}
			if !limitation {
				t.Fatal("tab 2 lost the claim without an explicit limitation caption")
			}
			if n := prov.totalRecapCalls(); n != 1 {
				t.Fatalf("recap synthesis calls = %d, want 1", n)
			}
		})
	}
}
