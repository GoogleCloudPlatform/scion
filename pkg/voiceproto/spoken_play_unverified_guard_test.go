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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
)

// TestSpokenPlay_UnverifiedGuard_RejectsForgedPlaybackCalls verifies the
// independent Hub-side fail-closed guard on Session: any play_pending, play_it,
// play_ordinal, or play_sender tool call without a verified user transcript
// (nil, unavailable, conflicting, non-final, canceled, or empty evidence) is
// rejected inertly with zero body disclosure, zero played credit, and zero
// dispatches. All erroneous tool calls here are offline harness simulations
// (not observed live provider behavior).
func TestSpokenPlay_UnverifiedGuard_RejectsForgedPlaybackCalls(t *testing.T) {
	const secretBody = "orchid lantern completed three green artifacts"

	evidenceCases := []struct {
		name string
		ev   *InputEvidence
	}{
		{name: "missing_nil_evidence", ev: nil},
		{name: "unavailable_evidence", ev: &InputEvidence{Source: "openai_input_transcription", Final: true, Unavailable: true, Text: "play it"}},
		{name: "conflicting_evidence", ev: &InputEvidence{Source: "openai_input_transcription", Final: true, Conflicting: true, Text: "play it"}},
		{name: "non_final_evidence", ev: &InputEvidence{Source: "openai_input_transcription", Final: false, Text: "play it"}},
		{name: "empty_text_evidence", ev: &InputEvidence{Source: "openai_input_transcription", Final: true, Text: "   "}},
	}

	forgedIntents := []struct {
		name   string
		intent SpokenPlayIntent
	}{
		{name: "play_pending", intent: SpokenPlayIntent{Kind: SpokenPlayPending}},
		{name: "play_it", intent: SpokenPlayIntent{Kind: SpokenPlayIt}},
		{name: "play_ordinal", intent: SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: 1}},
		{name: "play_sender", intent: SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "scout"}},
	}

	for _, ec := range evidenceCases {
		for _, fi := range forgedIntents {
			t.Run(ec.name+"/"+fi.name, func(t *testing.T) {
				h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
					return UnreadUpdatesCount{Count: 0, Complete: true}, nil
				})
				h.deliverReply("rep1", "Scout", secretBody, false)
				h.present()

				// First list replies via unverified audio-only list so spokenPresented
				// is populated and the honest tap hint is verified.
				h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
					return ProviderPlan{
						PendingReplyCall: &PendingReplyCall{
							ProviderToolCallID: "c_list",
							Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
						},
					}, nil
				}
				listCap, _ := h.sayAudio()
				wantList := "You have one reply from Scout. " + UnverifiedSelectionHint
				if listCap != wantList {
					t.Fatalf("unverified list caption = %q, want %q", listCap, wantList)
				}
				if played := h.drainReplyPlay(); played != "" {
					t.Fatalf("list must not play, played %q", played)
				}

				// Now simulate an erroneous/forged playback tool call under the
				// unverified evidence condition.
				h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
					return ProviderPlan{
						Evidence: ec.ev,
						PendingReplyCall: &PendingReplyCall{
							ProviderToolCallID: "c_forged",
							Intent:             fi.intent,
						},
					}, nil
				}
				gotCap, _ := h.sayAudio()
				if gotCap != "" {
					t.Fatalf("forged unverified %s spoke caption %q, want empty", fi.name, gotCap)
				}
				if strings.Contains(gotCap, secretBody) {
					t.Fatalf("reply body leaked in caption: %q", gotCap)
				}
				if played := h.drainReplyPlay(); played != "" {
					t.Fatalf("forged unverified %s admitted playback for %q", fi.name, played)
				}
				h.assertSafeInvariants(gotCap, secretBody, "rep1")
			})
		}
	}
}

// TestSpokenPlay_UnverifiedSession_HonestHintAndTrustedTextPreserved verifies
// that when ProviderHasVerifiedSpeechInput is false:
//   - list hints say exactly "Tap Play on the reply card." (never "Say 'play it'")
//   - trusted text commands still work
//   - explicit card tap (card.action("selected")) still plays and completes.
func TestSpokenPlay_UnverifiedSession_HonestHintAndTrustedTextPreserved(t *testing.T) {
	ctx := context.Background()
	prov := &catalogStubProvider{}
	disp := NewSimDispatcher(nil)
	sess := NewSession(prov, disp, SessionConfig{
		CatalogFacts: &catalog.SessionFacts{
			Revision:                       1,
			Provider:                       "gemini",
			VoiceQueueReadAvailable:        true,
			ProviderHasVerifiedSpeechInput: false,
		},
	})
	sess.SetSpokenPlayAllowed(true)
	ready := helloForCatalogTest(sess, []string{CapabilityPlayRetryV1}, false)
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []IncomingReply{
		{MessageID: "m1", Sender: "Scout", SenderAgentID: "ag1", Project: "Atlas", Summary: "First body.", FrameCount: 2},
		{MessageID: "m2", Sender: "Ada", SenderAgentID: "ag2", Project: "Atlas", Summary: "Second body.", FrameCount: 2},
	} {
		if err := sess.DeliverDelayedReply(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceActive, MicState: MicStateOnDevice,
	}); err != nil {
		t.Fatal(err)
	}
	sess.DrainOutboundOrdered()

	// Trusted text "Any replies?" on an unverified-speech provider still uses
	// the honest selection hint ("Tap Play on the reply card.") rather than
	// promising voice "play it".
	msgs := runCatalogTextTurn(t, sess, ready.Epoch, "u_text_list", "Any replies?")
	capMsg, _ := firstAssistantCaption(msgs)
	wantList := "You have two replies, from Scout and Ada. Tap Play on the reply card."
	if capMsg.Text != wantList {
		t.Fatalf("caption = %q, want %q", capMsg.Text, wantList)
	}

	// Trusted text "play the first one" still admits playback for m1.
	runCatalogTextTurn(t, sess, ready.Epoch, "u_text_play", "play the first one")
	sess.RunPendingCardPlay(ctx, nil, nil)
	var playedM1 bool
	for _, it := range sess.DrainOutboundOrdered() {
		if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply && len(ps.MessageIDs) == 1 && ps.MessageIDs[0] == "m1" {
			playedM1 = true
		}
	}
	if !playedM1 {
		t.Fatal("trusted text selection must remain preserved on unverified-speech sessions")
	}

	// Explicit card tap on m2 plays m2 and completes on ack.
	if err := sess.HandleCardAction(ctx, CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ready.Epoch,
		MessageID: "m2", Action: CardActionSelected, AttemptID: "tap_m2",
	}); err != nil {
		t.Fatal(err)
	}
	sess.RunPendingCardPlay(ctx, nil, nil)
	var m2Start *PlaybackStartMessage
	var m2EndSeq int64
	for _, it := range sess.DrainOutboundOrdered() {
		if ps, ok := it.Message.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply && len(ps.MessageIDs) == 1 && ps.MessageIDs[0] == "m2" {
			cp := ps
			m2Start = &cp
		}
		if pe, ok := it.Message.(PlaybackEndMessage); ok && m2Start != nil && pe.PlaybackID == m2Start.PlaybackID {
			m2EndSeq = pe.LastSentSeq
		}
	}
	if m2Start == nil {
		t.Fatal("explicit card tap must play m2")
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
		Generation: m2Start.Generation, PlaybackID: m2Start.PlaybackID, Seq: m2EndSeq, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatal(err)
	}
	if rec, ok := sess.Reply("m2"); !ok || !rec.Completed {
		t.Fatalf("expected m2 completed after explicit tap + ack, got ok=%v rec=%+v", ok, rec)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatched %d messages, want 0", len(disp.SentDMs()))
	}
}

// TestSpokenPlay_UnverifiedGuard_ContradictoryFinalEvidenceRejected pins that
// when catalog ProviderHasVerifiedSpeechInput is false, even a contradictory
// final InputEvidence attached to an audio-only ProviderPlan is never trusted
// to admit play_pending, play_it, play_ordinal, or play_sender, while
// navigate_updates, list, trusted text, and verified-provider positives remain
// preserved. All contradictory provider plans here are offline harness
// simulations (not observed live provider behavior).
func TestSpokenPlay_UnverifiedGuard_ContradictoryFinalEvidenceRejected(t *testing.T) {
	const secretBody = "orchid lantern completed three green artifacts"

	playCases := []struct {
		name   string
		text   string
		intent SpokenPlayIntent
	}{
		{name: "play_pending", text: "read my pending reply", intent: SpokenPlayIntent{Kind: SpokenPlayPending}},
		{name: "play_it", text: "play it", intent: SpokenPlayIntent{Kind: SpokenPlayIt}},
		{name: "play_ordinal", text: "play the first one", intent: SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: 1}},
		{name: "play_sender", text: "play the one from Scout", intent: SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "scout"}},
	}

	for _, tc := range playCases {
		t.Run("unverified_catalog_rejects_"+tc.name, func(t *testing.T) {
			h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: true}, nil
			})
			h.sess.mu.Lock()
			h.sess.hasCatalog = true
			h.sess.catalogFacts.ProviderHasVerifiedSpeechInput = false
			h.sess.mu.Unlock()

			h.deliverReply("rep1", "Scout", secretBody, false)
			h.present()

			// Populate spokenPresented via unverified list first.
			h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					PendingReplyCall: &PendingReplyCall{
						ProviderToolCallID: "c_list",
						Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
					},
				}, nil
			}
			listCap, _ := h.sayAudio()
			wantList := "You have one reply from Scout. " + UnverifiedSelectionHint
			if listCap != wantList {
				t.Fatalf("list caption = %q, want %q", listCap, wantList)
			}

			// Forced contradictory final InputEvidence despite ProviderHasVerifiedSpeechInput=false.
			h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					Evidence: &InputEvidence{
						Source: "gemini_input_transcription",
						Final:  true,
						Text:   tc.text,
					},
					PendingReplyCall: &PendingReplyCall{
						ProviderToolCallID: "c_contradictory",
						Intent:             tc.intent,
					},
				}, nil
			}
			gotCap, _ := h.sayAudio()
			if gotCap != "" {
				t.Fatalf("%s with contradictory final evidence spoke %q, want empty", tc.name, gotCap)
			}
			if played := h.drainReplyPlay(); played != "" {
				t.Fatalf("%s with contradictory final evidence played %q, want none", tc.name, played)
			}
			h.assertSafeInvariants(gotCap, secretBody, "rep1")
		})

		t.Run("verified_catalog_admits_"+tc.name, func(t *testing.T) {
			h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: true}, nil
			})
			h.sess.mu.Lock()
			h.sess.hasCatalog = true
			h.sess.catalogFacts.ProviderHasVerifiedSpeechInput = true
			h.sess.mu.Unlock()

			h.deliverReply("rep1", "Scout", secretBody, false)
			h.present()

			h.sayText("Any replies?")
			h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					Evidence: &InputEvidence{
						Source: "openai_input_transcription",
						Final:  true,
						Text:   tc.text,
					},
					PendingReplyCall: &PendingReplyCall{
						ProviderToolCallID: "c_verified",
						Intent:             tc.intent,
					},
				}, nil
			}
			h.sayAudio()
			if played := h.drainReplyPlay(); played != "rep1" {
				t.Fatalf("verified %s played %q, want rep1", tc.name, played)
			}
			if n := len(h.disp.SentDMs()); n != 0 {
				t.Fatalf("dispatched %d messages, want 0", n)
			}
		})
	}

	t.Run("unverified_catalog_preserves_nav_list_and_trusted_text", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 0, Complete: true}, nil
		})
		h.sess.mu.Lock()
		h.sess.hasCatalog = true
		h.sess.catalogFacts.ProviderHasVerifiedSpeechInput = false
		h.sess.mu.Unlock()

		h.deliverReply("rep1", "Scout", secretBody, false)
		h.present()

		// Contradictory final evidence on navigate_updates still uses safe copy
		// (never stating an exact count).
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				Evidence: &InputEvidence{
					Source: "gemini_input_transcription",
					Final:  true,
					Text:   "read pending updates",
				},
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_nav",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayUpdatesNav},
				},
			}, nil
		}
		navCap, _ := h.sayAudio()
		if navCap != "Open Updates to choose a card." {
			t.Fatalf("navigate_updates caption = %q, want safe copy", navCap)
		}

		// List still works with honest tap hint.
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				Evidence: &InputEvidence{
					Source: "gemini_input_transcription",
					Final:  true,
					Text:   "any replies?",
				},
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_list",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
				},
			}, nil
		}
		listCap, _ := h.sayAudio()
		wantList := "You have one reply from Scout. " + UnverifiedSelectionHint
		if listCap != wantList {
			t.Fatalf("list caption = %q, want %q", listCap, wantList)
		}

		// Trusted text input remains preserved independently of provider capability.
		h.sayText("Read my pending reply")
		if played := h.drainReplyPlay(); played != "rep1" {
			t.Fatalf("trusted text played %q, want rep1", played)
		}
		if n := len(h.disp.SentDMs()); n != 0 {
			t.Fatalf("dispatched %d messages, want 0", n)
		}
	})
}
