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
	"strings"
	"testing"
	"time"
)

func TestMatchSpokenPlayIntent(t *testing.T) {
	cases := []struct {
		in   string
		want SpokenPlayIntent
		ok   bool
	}{
		{"Any replies?", SpokenPlayIntent{Kind: SpokenPlayList}, true},
		{"do I have any pending replies", SpokenPlayIntent{Kind: SpokenPlayList}, true},
		{"Read my pending reply", SpokenPlayIntent{Kind: SpokenPlayPending}, true},
		{"Play it.", SpokenPlayIntent{Kind: SpokenPlayIt}, true},
		{"okay, read it to me please", SpokenPlayIntent{Kind: SpokenPlayIt}, true},
		{"read the full reply", SpokenPlayIntent{Kind: SpokenPlayIt, Full: true}, true},
		{"play the second one", SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: 2}, true},
		{"play the last one", SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: -1}, true},
		{"play the one from Scout", SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "scout"}, true},
		{"play the one from José", SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "josé"}, true},
		{"read Zoë's reply", SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "zoë"}, true},
		{"read Ada's reply", SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "ada"}, true},
		// Quoted data and unrelated speech never match.
		{`He said "play it"`, SpokenPlayIntent{}, false},
		{`"play it"`, SpokenPlayIntent{}, false},
		{`Say 'play it' to hear it.`, SpokenPlayIntent{}, false},
		{"tell scout to play it", SpokenPlayIntent{}, false},
		{"play it again later and send a note", SpokenPlayIntent{}, false},
		{"", SpokenPlayIntent{}, false},
	}
	for _, tc := range cases {
		got, ok := MatchSpokenPlayIntent(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("MatchSpokenPlayIntent(%q) = %+v,%v want %+v,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

type spokenPlayHarness struct {
	t     *testing.T
	sess  *Session
	disp  *SimDispatcher
	epoch uint64
	n     int
}

func newSpokenPlayHarness(t *testing.T, allowed bool) *spokenPlayHarness {
	t.Helper()
	disp := NewSimDispatcher(defaultTestAgents())
	sess := NewSession(&catalogStubProvider{}, disp, SessionConfig{
		SessionID:          "vs_spoken_play",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	sess.SetSpokenPlayAllowed(allowed)
	ready := helloForCatalogTest(sess, []string{CapabilityPlayRetryV1}, false)
	h := &spokenPlayHarness{t: t, sess: sess, disp: disp, epoch: ready.Epoch}
	// Away so deliveries stay pending, then return to an idle open mic.
	h.must(sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceAway,
	}))
	return h
}

func (h *spokenPlayHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *spokenPlayHarness) deliver(id, sender string) {
	h.t.Helper()
	h.must(h.sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: id, Sender: sender, SenderAgentID: "agent-" + strings.ToLower(sender), Project: "red",
		Summary: "Synthetic status from " + sender + ".", FrameCount: 2,
	}))
}

func (h *spokenPlayHarness) present() {
	h.t.Helper()
	h.must(h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceActive, MicState: MicStateOnDevice,
	}))
	h.sess.DrainOutboundOrdered()
}

// say runs one trusted-transcript turn and returns the assistant caption.
func (h *spokenPlayHarness) say(text string) string {
	h.t.Helper()
	h.n++
	msgs := runCatalogTextTurn(h.t, h.sess, h.epoch, "u"+string(rune('a'+h.n)), text)
	c, _ := firstAssistantCaption(msgs)
	return c.Text
}

// drainPlay runs any admitted card play and returns the message ID that began
// reply playback ("" when none did).
func (h *spokenPlayHarness) drainPlay() string {
	h.t.Helper()
	h.sess.RunPendingCardPlay(context.Background(), nil, nil)
	played := ""
	for _, it := range h.sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply && len(m.MessageIDs) > 0 {
			played = m.MessageIDs[0]
		}
	}
	return played
}

func (h *spokenPlayHarness) assertNoSends() {
	h.t.Helper()
	if n := len(h.disp.SentDMs()); n != 0 {
		h.t.Fatalf("spoken playback dispatched %d messages, want 0", n)
	}
	if h.sess.HasActiveInput() {
		h.t.Fatal("mic must not start automatically")
	}
}

func TestSpokenPlay_SingleReply_ListThenPlayIt(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.present()

	if got := h.say("Any replies?"); got != "You have one reply from Scout. Say 'play it' to hear it." {
		t.Fatalf("caption = %q", got)
	}
	if id := h.drainPlay(); id != "" {
		t.Fatalf("listing must not play, played %q", id)
	}
	h.say("play it")
	if id := h.drainPlay(); id != "m1" {
		t.Fatalf("played %q, want m1", id)
	}
	rec, _ := h.sess.Reply("m1")
	if rec.PlaybackState != CardPlaybackPlaying {
		t.Fatalf("state = %v, want playing", rec.PlaybackState)
	}
	h.assertNoSends()
}

func TestSpokenPlay_DirectReadPlaysImmediately(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.present()
	h.say("Read my pending reply")
	if id := h.drainPlay(); id != "m1" {
		t.Fatalf("played %q, want m1", id)
	}
	h.assertNoSends()
}

func TestSpokenPlay_MultipleBySenderAndOrdinalWithInterveningArrival(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.deliver("m2", "Ada")
	h.present()
	want := "You have two replies, from Scout and Ada. Say 'play the first one' or 'play the one from Scout'."
	if got := h.say("any replies"); got != want {
		t.Fatalf("caption = %q", got)
	}
	// A new arrival between list and selection must not move the target.
	h.deliver("m3", "Zed")
	h.say("play the second one")
	if id := h.drainPlay(); id != "m2" {
		t.Fatalf("played %q, want m2 (Ada)", id)
	}
	// Sender selection against the same list.
	h.say("play the one from Scout")
	if id := h.drainPlay(); id != "m1" {
		t.Fatalf("played %q, want m1 (Scout)", id)
	}
	// Zed was never presented: "play it" must not pick it up silently.
	if got := h.say("play it"); !strings.HasPrefix(got, "Which reply?") {
		t.Fatalf("caption = %q", got)
	}
	if id := h.drainPlay(); id != "" {
		t.Fatalf("unpresented reply played: %q", id)
	}
	h.assertNoSends()
}

func TestSpokenPlay_AmbiguityAndMisses(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.deliver("m2", "Scout")
	h.deliver("m3", "Ada")
	h.present()
	h.say("any replies")

	if got := h.say("play it"); !strings.HasPrefix(got, "Which reply?") {
		t.Fatalf("play it with a list: %q", got)
	}
	if got := h.say("play the one from scout"); got != "I have more than one reply from scout. Say 'play the first one' or 'play the second one'." {
		t.Fatalf("ambiguous sender: %q", got)
	}
	if got := h.say("play the one from Nobody"); !strings.HasPrefix(got, "I don't see a reply from nobody in that list.") {
		t.Fatalf("unknown sender: %q", got)
	}
	if got := h.say("play the fifth one"); !strings.HasPrefix(got, "That list only has three.") {
		t.Fatalf("ordinal out of range: %q", got)
	}
	if id := h.drainPlay(); id != "" {
		t.Fatalf("clarification must not play, played %q", id)
	}
	h.assertNoSends()
}

func TestSpokenPlay_DismissedAndRevokedBeforePlay(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.deliver("m2", "Ada")
	h.present()
	h.say("any replies")

	h.must(h.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: h.epoch, MessageID: "m1", Action: CardActionDismissed,
	}))
	h.sess.DrainOutboundOrdered()
	if got := h.say("play the first one"); got != "That reply is no longer available." {
		t.Fatalf("dismissed: %q", got)
	}

	h.sess.SetAccessChecker(func(_ context.Context, id string) bool { return id != "agent-ada" })
	if got := h.say("play the one from Ada"); got != "I can't play that reply because access to its sender has changed." {
		t.Fatalf("revoked: %q", got)
	}
	if id := h.drainPlay(); id != "" {
		t.Fatalf("played %q after dismissal/revocation", id)
	}
	if rec, _ := h.sess.Reply("m2"); rec.Completed {
		t.Fatal("revoked reply must not complete")
	}
	h.assertNoSends()
}

func TestSpokenPlay_RevokedSenderNotListed(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.present()
	h.sess.SetAccessChecker(func(context.Context, string) bool { return false })
	if got := h.say("any replies"); got != "You have no pending replies." {
		t.Fatalf("caption = %q", got)
	}
}

func TestSpokenPlay_QuotedAndAudioOnlyInert(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.present()
	h.say("any replies")
	for _, text := range []string{
		`She said "play it" earlier`,
		`"play it"`,
		"You have one reply from Scout. Say 'play it' to hear it.",
		"",
	} {
		h.say(text)
		if id := h.drainPlay(); id != "" {
			t.Fatalf("%q played %q", text, id)
		}
	}
	h.assertNoSends()
}

func TestSpokenPlay_DisabledOffersNothing(t *testing.T) {
	h := newSpokenPlayHarness(t, false)
	h.deliver("m1", "Scout")
	h.present()
	for _, text := range []string{"any replies", "play it", "read my pending reply"} {
		if got := h.say(text); strings.Contains(got, "play it") || strings.Contains(got, "reply from Scout") {
			t.Fatalf("%q offered playback while disabled: %q", text, got)
		}
		if id := h.drainPlay(); id != "" {
			t.Fatalf("%q played %q while disabled", text, id)
		}
	}
}

func TestSpokenPlay_RestoredVersusNewWording(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.must(h.sess.DeliverInitialBacklog(context.Background(), []IncomingReply{{
		MessageID: "b1", Sender: "Ada", SenderAgentID: "agent-ada", Project: "red", Summary: "Earlier note.", FrameCount: 2,
	}}))
	h.present()
	if got := h.say("any replies"); got != "You still have one reply from Ada waiting. Say 'play it' to hear it." {
		t.Fatalf("restored: %q", got)
	}
	h.deliver("m1", "Scout")
	want := "You have two replies: one still waiting from Ada and a new one from Scout. Say 'play the first one' or 'play the one from Ada'."
	if got := h.say("any replies"); got != want {
		t.Fatalf("mixed: %q", got)
	}
}

func TestSpokenPlay_CompletionSettlesPlayedAndBargeInStops(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.deliver("m2", "Ada")
	h.present()
	h.say("any replies")

	// Play the first; completion settles it as played.
	h.say("play the first one")
	h.sess.RunPendingCardPlay(context.Background(), nil, nil)
	var pb PlaybackStartMessage
	for _, it := range h.sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			pb = m
		}
	}
	if pb.PlaybackID == "" {
		t.Fatal("no reply playback started")
	}
	h.must(h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.epoch, PlaybackID: pb.PlaybackID,
		Generation: pb.Generation, Seq: int64(pb.TotalFrames - 1), Status: PlaybackAckCompleted,
	}))
	h.sess.DrainOutboundOrdered()
	if rec, _ := h.sess.Reply("m1"); !rec.Completed {
		t.Fatalf("m1 = %+v, want completed (played)", rec)
	}

	// Play the second, then barge in with new input: playback must stop.
	h.say("play the second one")
	if id := h.drainPlay(); id != "m2" {
		t.Fatalf("played %q, want m2", id)
	}
	h.must(h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: "barge", StreamID: 9,
		Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_barge", ""))
	if rec, _ := h.sess.Reply("m2"); rec.Completed {
		t.Fatal("barge-in must not mark the interrupted reply played")
	}
	for _, it := range h.sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			t.Fatal("audio frame emitted after barge-in")
		}
	}
	if n := len(h.disp.SentDMs()); n != 0 {
		t.Fatalf("dispatched %d messages, want 0", n)
	}
}

func TestParsePendingReplyArgs(t *testing.T) {
	good := map[string]SpokenPlayIntent{
		"list":         {Kind: SpokenPlayList},
		"play_pending": {Kind: SpokenPlayPending},
		"play_it":      {Kind: SpokenPlayIt},
	}
	for action, want := range good {
		got, err := ParsePendingReplyArgs(map[string]any{"action": action})
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v", action, got, err)
		}
	}
	if got, err := ParsePendingReplyArgs(map[string]any{"action": "play_ordinal", "ordinal": float64(2), "full": true}); err != nil || got != (SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: 2, Full: true}) {
		t.Errorf("ordinal: %+v, %v", got, err)
	}
	if got, err := ParsePendingReplyArgs(map[string]any{"action": "play_sender", "sender": " Scout "}); err != nil || got.Sender != "scout" {
		t.Errorf("sender: %+v, %v", got, err)
	}
	bad := []map[string]any{
		{"action": "send"},
		{"action": "play_it", "body": "hi"},
		{"action": "play_ordinal"},
		{"action": "play_ordinal", "ordinal": float64(0)},
		{"action": "play_ordinal", "ordinal": float64(13)},
		{"action": "play_sender", "sender": `x"; drop`},
		{"action": "play_it", "full": "yes"},
	}
	for _, args := range bad {
		if _, err := ParsePendingReplyArgs(args); err == nil {
			t.Errorf("expected error for %v", args)
		}
	}
}

// A tool call with a trusted transcript that is not itself the command (quoted
// data) is inert; with a matching transcript the transcript decides, not the
// model's arguments.
func TestSpokenPlay_ToolCallCorroboration(t *testing.T) {
	h := newSpokenPlayHarness(t, true)
	h.deliver("m1", "Scout")
	h.deliver("m2", "Ada")
	h.present()
	h.say("any replies")
	h.sess.provider.(*catalogStubProvider).planFn = func(UtteranceRequest) (ProviderPlan, error) {
		return ProviderPlan{PendingReplyCall: &PendingReplyCall{
			ProviderToolCallID: "c1", Intent: SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: 1},
		}}, nil
	}
	// Quoted transcript: inert despite the call.
	// (The fast path ignores quoted text, so the plan path runs and must reject it.)
	h.say(`She said "play the first one"`)
	if id := h.drainPlay(); id != "" {
		t.Fatalf("quoted command played %q", id)
	}
	// Matching transcript wins over the model's ordinal.
	h.say("play the second one")
	if id := h.drainPlay(); id != "m2" {
		t.Fatalf("played %q, want m2 (transcript decides)", id)
	}
	h.assertNoSends()
}
