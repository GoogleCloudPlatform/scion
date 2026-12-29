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
// (scripted simulator provider, no live model) with two tabs. The tab that
// wins the recap claim speaks the recap and its session focus ledger holds the
// recap items in spoken order, so zero-click follow-ups need no card
// selection. The tab that loses the claim stays single-speaker (no second
// recap) but must give an explicit written limitation rather than a bare cue.
func TestHandler_RecapFocusLedgerAndClaimLostLimitation(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	mk := func(n int, id, body, label string) ResolvedReply {
		return ResolvedReply{
			ReplyID: "rep_" + id, SenderAgentID: "ag_gp",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg_" + id, SourceKey: "message:msg_" + id, ReplyToMessageID: "q" + id, Sender: "garden-planner", SenderAgentID: "ag_gp",
				Project: "yard", ProjectID: "pr_yard", Summary: body, ParentVerified: true, ParentLabel: label,
				SensitivityChecked: true, CreatedAt: now.Add(-time.Duration(n) * time.Minute),
			},
		}
	}
	replies := []ResolvedReply{
		mk(3, "1", "Basil for the window.", "window"),
		mk(2, "2", "Mint for the patio.", "patio"),
		mk(1, "3", "Thyme for the border.", "border"),
	}
	deps := newRecapHubFakeDeps(replies)
	deps.markRecapEntered = make(chan []string, 4)
	deps.markRecapRelease = make(chan struct{}) // hold the claim through tab 2's connect
	defer close(deps.markRecapRelease)

	prov := newRecapMockProvider("The garden planner picked basil for the window, mint for the patio, and thyme for the border.")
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
		Generator: &replyrender.FakeGenerator{Response: "The garden planner picked basil for the window, mint for the patio, and thyme for the border."},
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
	_ = ready1

	mu.Lock()
	tab1 := sessions[0]
	mu.Unlock()
	got := tab1.FocusedAnswerSources()
	if len(got) != 3 || got[0].MessageID != "msg_1" || got[1].MessageID != "msg_2" || got[2].MessageID != "msg_3" {
		t.Fatalf("tab 1 focus ledger = %+v, want recap items in spoken order", got)
	}

	// Complete tab 1's playback so it enters the (blocked) durable write while
	// still holding the claim, then connect tab 2.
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
}
