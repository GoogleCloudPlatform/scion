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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPendingReplyToolDeclarations_DistinguishUpdatesFromRequests inspects the
// actual tool declaration constants and schema independently of any scripted
// provider choice.
func TestPendingReplyToolDeclarations_DistinguishUpdatesFromRequests(t *testing.T) {
	if PendingReplyToolName != "play_pending_reply" {
		t.Fatalf("PendingReplyToolName = %q, want play_pending_reply", PendingReplyToolName)
	}
	desc := PendingReplyToolDescription
	for _, want := range []string{"Updates", "Requests", "navigate_updates", "navigation-only"} {
		if !strings.Contains(desc, want) {
			t.Errorf("PendingReplyToolDescription missing %q: %q", want, desc)
		}
	}
	if !strings.Contains(desc, "separate surfaces") {
		t.Errorf("PendingReplyToolDescription must explicitly separate Updates from Requests: %q", desc)
	}

	schema := PendingReplyToolSchema()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties missing or wrong type: %T", schema["properties"])
	}
	// Preserve closed 4-property schema contract.
	if len(props) != 4 {
		t.Fatalf("len(properties) = %d, want 4", len(props))
	}
	actionProp, ok := props["action"].(map[string]any)
	if !ok {
		t.Fatalf("action property missing: %#v", props["action"])
	}
	enumVals, ok := actionProp["enum"].([]string)
	if !ok {
		t.Fatalf("action enum wrong type: %T", actionProp["enum"])
	}
	for _, want := range []string{"navigate_updates", "list", "play_pending", "play_it", "play_ordinal", "play_sender"} {
		if !slices.Contains(enumVals, want) {
			t.Errorf("action enum missing %q: %v", want, enumVals)
		}
	}
	actionDesc, _ := actionProp["description"].(string)
	for _, want := range []string{"navigate_updates", "Updates", "Requests", "navigation-only"} {
		if !strings.Contains(actionDesc, want) {
			t.Errorf("action description missing %q: %q", want, actionDesc)
		}
	}

	got, err := ParsePendingReplyArgs(map[string]any{"action": "navigate_updates"})
	if err != nil {
		t.Fatalf("ParsePendingReplyArgs(navigate_updates) error: %v", err)
	}
	if got != (SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}) {
		t.Fatalf("ParsePendingReplyArgs(navigate_updates) = %+v, want SpokenPlayUpdatesNav", got)
	}
	if _, err := ParsePendingReplyArgs(map[string]any{"action": "navigate_updates", "body": "send"}); err == nil {
		t.Fatal("ParsePendingReplyArgs must reject unknown fields on navigate_updates")
	}
}

func TestMatchSpokenPlayIntent_UpdatesNavBeforeReplySelection(t *testing.T) {
	cases := []struct {
		in   string
		want SpokenPlayIntent
		ok   bool
	}{
		// Explicit Updates requests.
		{"read pending updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"Read pending updates.", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"any updates?", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"do I have any pending updates?", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"are there any unread updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"check pending updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"check my updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"list my pending updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"read my updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"read my pending updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"play pending updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"what pending updates do I have?", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"please, read pending updates now", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		{"open updates", SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true},
		// Positive reply controls remain intact.
		{"any replies?", SpokenPlayIntent{Kind: SpokenPlayList}, true},
		{"read my pending reply", SpokenPlayIntent{Kind: SpokenPlayPending}, true},
		{"read my pending replies", SpokenPlayIntent{Kind: SpokenPlayPending}, true},
		{"play it", SpokenPlayIntent{Kind: SpokenPlayIt}, true},
		{"play the first one", SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: 1}, true},
		{"play the one from BuildA", SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "builda"}, true},
		// Quoted data, dictated messages, and unrelated update phrases must not match.
		{`He said "read pending updates"`, SpokenPlayIntent{}, false},
		{`"any updates"`, SpokenPlayIntent{}, false},
		{"tell BuildA to read pending updates", SpokenPlayIntent{}, false},
		{"send an update to BuildB", SpokenPlayIntent{}, false},
		{"what is the update on the build", SpokenPlayIntent{}, false},
	}
	for _, tc := range cases {
		got, ok := MatchSpokenPlayIntent(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("MatchSpokenPlayIntent(%q) = %+v,%v want %+v,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

type updatesRoutingHarness struct {
	t        *testing.T
	sess     *Session
	provider *catalogStubProvider
	disp     *SimDispatcher
	epoch    uint64
	n        int
}

func newUpdatesRoutingHarness(t *testing.T, proactive bool, counter UnreadUpdatesCounter) *updatesRoutingHarness {
	t.Helper()
	prov := &catalogStubProvider{}
	disp := NewSimDispatcher(defaultTestAgents())
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:          "vs_updates_routing",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	sess.SetSpokenPlayAllowed(true)
	sess.SetProactiveAllowed(proactive)
	caps := []string{CapabilityPlayRetryV1}
	if proactive {
		caps = append(caps, CapabilityProactive)
	}
	ready := helloForCatalogTest(sess, caps, proactive)
	if counter != nil {
		sess.SetUnreadUpdatesCounter(counter)
	}
	h := &updatesRoutingHarness{t: t, sess: sess, provider: prov, disp: disp, epoch: ready.Epoch}
	h.must(sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceAway,
	}))
	return h
}

func (h *updatesRoutingHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *updatesRoutingHarness) deliverReply(id, sender, secretBody string, restored bool) {
	h.t.Helper()
	in := IncomingReply{
		MessageID:     id,
		Sender:        sender,
		SenderAgentID: "agent-" + strings.ToLower(sender),
		Project:       "red",
		Summary:       secretBody,
		FrameCount:    2,
	}
	if restored {
		h.must(h.sess.DeliverInitialBacklog(context.Background(), []IncomingReply{in}))
		return
	}
	h.must(h.sess.DeliverDelayedReply(context.Background(), in))
}

func (h *updatesRoutingHarness) present() {
	h.t.Helper()
	h.must(h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceActive, MicState: MicStateOnDevice,
	}))
	h.sess.DrainOutboundOrdered()
}

func (h *updatesRoutingHarness) sayText(text string) (string, []Message) {
	h.t.Helper()
	h.n++
	msgs := runCatalogTextTurn(h.t, h.sess, h.epoch, "ut"+string(rune('a'+h.n%26))+strings.Repeat("x", h.n/26), text)
	c, _ := firstAssistantCaption(msgs)
	return c.Text, msgs
}

// sayAudio runs an audio-only committed turn (in.Transcript == "") using the
// provider's configured planFn.
func (h *updatesRoutingHarness) sayAudio() (string, []Message) {
	h.t.Helper()
	h.n++
	uid := "ua" + string(rune('a'+h.n%26)) + strings.Repeat("y", h.n/26)
	msgs := runCatalogTextTurn(h.t, h.sess, h.epoch, uid, "")
	c, _ := firstAssistantCaption(msgs)
	return c.Text, msgs
}

func (h *updatesRoutingHarness) drainReplyPlay() string {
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

func (h *updatesRoutingHarness) assertSafeInvariants(caption, secretBody string, replyIDs ...string) {
	h.t.Helper()
	if n := len(h.disp.SentDMs()); n != 0 {
		h.t.Fatalf("dispatched %d messages, want 0", n)
	}
	if h.sess.HasActiveInput() {
		h.t.Fatal("mic must not start automatically")
	}
	if strings.Contains(caption, "Play") || strings.Contains(strings.ToLower(caption), "tap play") {
		h.t.Fatalf("caption must not promise Play while #13183 is unresolved: %q", caption)
	}
	if secretBody != "" && strings.Contains(caption, secretBody) {
		h.t.Fatalf("caption disclosed reply body %q: %q", secretBody, caption)
	}
	for _, id := range replyIDs {
		rec, ok := h.sess.Reply(id)
		if !ok {
			h.t.Fatalf("reply %q disappeared", id)
		}
		if rec.Completed {
			h.t.Fatalf("reply %q falsely marked Completed (played credit)", id)
		}
		if rec.Dismissed {
			h.t.Fatalf("reply %q unexpectedly marked Dismissed", id)
		}
		if rec.PlaybackState == CardPlaybackPlaying {
			h.t.Fatalf("reply %q playback state = %v, want unplayed", id, rec.PlaybackState)
		}
	}
}

func TestSpokenPlay_UpdatesNav_TrustedTextAndVerifiedProviderInput(t *testing.T) {
	const secretBody = "SECRET_REPLY_BODY_DO_NOT_DISCLOSE"

	cases := []struct {
		name      string
		proactive bool
		counter   UnreadUpdatesCounter
		want      string
	}{
		{
			name:      "complete_two_unread",
			proactive: true,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 2, Complete: true}, nil
			},
			want: "You have two unread updates. Open Updates to choose a card.",
		},
		{
			name:      "complete_one_unread",
			proactive: true,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 1, Complete: true}, nil
			},
			want: "You have one unread update. Open Updates to choose a card.",
		},
		{
			name:      "complete_zero_unread",
			proactive: true,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: true}, nil
			},
			want: "You have no unread updates.",
		},
		{
			name:      "error_never_infers_zero",
			proactive: true,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{}, errors.New("store unavailable")
			},
			want: "Open Updates to choose a card.",
		},
		{
			name:      "incomplete_zero_never_infers_zero",
			proactive: true,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: false}, nil
			},
			want: "Open Updates to choose a card.",
		},
		{
			name:      "incomplete_nonzero_never_states_exact_count",
			proactive: true,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 2, Complete: false}, nil
			},
			want: "Open Updates to choose a card.",
		},
		{
			name:      "nil_counter_safe_copy",
			proactive: true,
			counter:   nil,
			want:      "Open Updates to choose a card.",
		},
		{
			name:      "proactive_not_negotiated_safe_copy",
			proactive: false,
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				t.Fatal("counter must not be called when proactive is not negotiated")
				return UnreadUpdatesCount{}, nil
			},
			want: "Open Updates to choose a card.",
		},
	}

	for _, tc := range cases {
		t.Run("trusted_text/"+tc.name, func(t *testing.T) {
			h := newUpdatesRoutingHarness(t, tc.proactive, tc.counter)
			h.deliverReply("repA", "BuildA", secretBody, true)
			h.present()

			got, _ := h.sayText("read pending updates")
			if got != tc.want {
				t.Fatalf("caption = %q, want %q", got, tc.want)
			}
			if played := h.drainReplyPlay(); played != "" {
				t.Fatalf("Updates nav played reply %q", played)
			}
			if strings.Contains(got, "BuildA") {
				t.Fatalf("Updates nav leaked reply sender BuildA: %q", got)
			}
			h.assertSafeInvariants(got, secretBody, "repA")
		})

		t.Run("verified_provider_input_with_misrouted_tool/"+tc.name, func(t *testing.T) {
			h := newUpdatesRoutingHarness(t, tc.proactive, tc.counter)
			h.deliverReply("repA", "BuildA", secretBody, true)
			h.present()
			// Provider has verified input transcription "read pending updates"
			// but misrouted its tool call to play_pending; deterministic intent
			// matching on verified input must win before reply selection.
			h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					Evidence: &InputEvidence{
						Source: "openai_input_transcription",
						Text:   "read pending updates",
						Final:  true,
					},
					PendingReplyCall: &PendingReplyCall{
						ProviderToolCallID: "c_misrouted",
						Intent:             SpokenPlayIntent{Kind: SpokenPlayPending},
					},
				}, nil
			}
			got, _ := h.sayAudio()
			if got != tc.want {
				t.Fatalf("caption = %q, want %q", got, tc.want)
			}
			if played := h.drainReplyPlay(); played != "" {
				t.Fatalf("verified Updates nav played reply %q", played)
			}
			h.assertSafeInvariants(got, secretBody, "repA")
		})

		t.Run("verified_provider_input_without_tool/"+tc.name, func(t *testing.T) {
			h := newUpdatesRoutingHarness(t, tc.proactive, tc.counter)
			h.deliverReply("repA", "BuildA", secretBody, true)
			h.present()
			// Verified provider input says "any updates?" even when provider
			// emits no PendingReplyCall.
			h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					Evidence: &InputEvidence{
						Source: "openai_input_transcription",
						Text:   "any updates?",
						Final:  true,
					},
					DirectReply: "I am not sure.",
				}, nil
			}
			got, _ := h.sayAudio()
			if got != tc.want {
				t.Fatalf("caption = %q, want %q", got, tc.want)
			}
			if played := h.drainReplyPlay(); played != "" {
				t.Fatalf("verified Updates nav played reply %q", played)
			}
			h.assertSafeInvariants(got, secretBody, "repA")
		})
	}
}

func TestSpokenPlay_AudioOnlyGemini_NavigateUpdatesSafeCopy(t *testing.T) {
	const secretBody = "SECRET_REPLY_BODY_GEMINI_NAV"
	counterCalled := 0
	h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
		counterCalled++
		return UnreadUpdatesCount{Count: 2, Complete: true}, nil
	})
	h.deliverReply("repA", "BuildA", secretBody, true)
	h.present()

	h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
		return ProviderPlan{
			PendingReplyCall: &PendingReplyCall{
				ProviderToolCallID: "c_nav",
				Intent:             SpokenPlayIntent{Kind: SpokenPlayUpdatesNav},
			},
		}, nil
	}

	got, _ := h.sayAudio()
	// Unverified audio-only planning must use safe navigation copy and must
	// not state an exact count.
	if got != "Open Updates to choose a card." {
		t.Fatalf("caption = %q, want %q", got, "Open Updates to choose a card.")
	}
	if counterCalled != 0 {
		t.Fatalf("unverified navigate_updates queried counter %d times, want 0", counterCalled)
	}
	if played := h.drainReplyPlay(); played != "" {
		t.Fatalf("navigate_updates played reply %q", played)
	}
	h.assertSafeInvariants(got, secretBody, "repA")
}

func TestSpokenPlay_AudioOnlyGemini_CompetingSources_FirstAndRepeatedMixedTurns(t *testing.T) {
	const secretBody = "SECRET_BUILDA_REPLY_BODY"

	// M1: distinct senders with overlap (2 unread Updates from BuildA & BuildB + 1 reply from BuildA).
	// M2: 2 unread Updates from same sender BuildB + 1 reply from BuildA.
	// Nil counter / counter error / incomplete: Updates state is unknown, never zero, so clarify.
	fixtures := []struct {
		name    string
		counter UnreadUpdatesCounter
	}{
		{
			name: "M1_distinct_senders_with_overlap",
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 2, Complete: true}, nil
			},
		},
		{
			name: "M2_two_updates_same_sender_B_plus_reply_from_A",
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				// Identity-deduped count of 2 distinct updates from BuildB.
				return UnreadUpdatesCount{Count: 2, Complete: true}, nil
			},
		},
		{
			name:    "missing_counter_nil",
			counter: nil,
		},
		{
			name: "counter_error_with_pending_reply",
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{}, errors.New("proactive store error")
			},
		},
		{
			name: "counter_incomplete_with_pending_reply",
			counter: func(context.Context) (UnreadUpdatesCount, error) {
				return UnreadUpdatesCount{Count: 0, Complete: false}, nil
			},
		},
	}

	// Exercise repeated unverified list turns (competing-source clarification)
	// and verify that forged/unverified play_pending fails closed inertly.
	sequences := []struct {
		name    string
		actions []SpokenPlayIntentKind
	}{
		{
			name:    "start_list_then_repeats",
			actions: []SpokenPlayIntentKind{SpokenPlayList, SpokenPlayList, SpokenPlayPending},
		},
		{
			name:    "forged_play_pending_then_list_clarifies",
			actions: []SpokenPlayIntentKind{SpokenPlayPending, SpokenPlayList, SpokenPlayPending},
		},
	}

	for _, fx := range fixtures {
		for _, seq := range sequences {
			t.Run(fx.name+"/"+seq.name, func(t *testing.T) {
				h := newUpdatesRoutingHarness(t, true, fx.counter)
				h.deliverReply("repA", "BuildA", secretBody, true)
				h.present()

				for i, kind := range seq.actions {
					h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
						return ProviderPlan{
							PendingReplyCall: &PendingReplyCall{
								ProviderToolCallID: "c_mixed",
								Intent:             SpokenPlayIntent{Kind: kind},
							},
						}, nil
					}
					got, _ := h.sayAudio()
					if kind == SpokenPlayPending {
						if got != "" {
							t.Fatalf("turn %d (unverified play_pending): caption = %q, want empty (fail closed)", i+1, got)
						}
					} else if got != "Do you mean Updates or replies in Requests?" {
						t.Fatalf("turn %d (kind=%d): caption = %q, want clarification", i+1, kind, got)
					}
					if strings.Contains(got, "BuildA") || strings.Contains(got, "BuildB") {
						t.Fatalf("turn %d: output must not name any sender: %q", i+1, got)
					}
					if played := h.drainReplyPlay(); played != "" {
						t.Fatalf("turn %d: competing-sources turn played reply %q", i+1, played)
					}
					h.assertSafeInvariants(got, secretBody, "repA")
				}
			})
		}
	}
}

func TestSpokenPlay_AudioOnlyGemini_UpdatesOnlyAndNeither(t *testing.T) {
	t.Run("updates_only_safe_copy_without_exact_count", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 2, Complete: true}, nil
		})
		h.present()
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_uonly",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
				},
			}, nil
		}
		got, _ := h.sayAudio()
		want := "You have no pending replies. Open Updates to choose a card."
		if got != want {
			t.Fatalf("caption = %q, want %q", got, want)
		}
		if strings.Contains(got, "two") || strings.Contains(got, "2") {
			t.Fatalf("unverified audio-only turn must not state exact Updates count: %q", got)
		}
		h.assertSafeInvariants(got, "")
	})

	t.Run("missing_counter_nil_with_zero_replies_offers_safe_navigation", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, nil)
		h.present()
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_nil_empty",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
				},
			}, nil
		}
		got, _ := h.sayAudio()
		want := "You have no pending replies. Open Updates to choose a card."
		if got != want {
			t.Fatalf("list: caption = %q, want %q", got, want)
		}
		h.assertSafeInvariants(got, "")

		// Unverified play_pending fails closed inertly.
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_nil_empty_play",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayPending},
				},
			}, nil
		}
		gotPlay, _ := h.sayAudio()
		if gotPlay != "" {
			t.Fatalf("unverified play_pending: caption = %q, want empty", gotPlay)
		}
		h.assertSafeInvariants(gotPlay, "")
	})

	t.Run("neither_replies_nor_updates", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 0, Complete: true}, nil
		})
		h.present()
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_none",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
				},
			}, nil
		}
		got, _ := h.sayAudio()
		if got != "You have no pending replies." {
			t.Fatalf("caption = %q, want %q", got, "You have no pending replies.")
		}
		h.assertSafeInvariants(got, "")
	})
}

func TestSpokenPlay_PositiveReplyControls_PreservedWithCompetingUpdates(t *testing.T) {
	const secretBody = "BuildA finished the check."

	t.Run("explicit_verified_list_then_play_it", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 2, Complete: true}, nil
		})
		h.deliverReply("repA", "BuildA", secretBody, false)
		h.present()

		got, _ := h.sayText("Any replies?")
		want := "You have one reply from BuildA. Say 'play it' to hear it."
		if got != want {
			t.Fatalf("caption = %q, want %q", got, want)
		}
		if played := h.drainReplyPlay(); played != "" {
			t.Fatalf("list must not play, played %q", played)
		}

		h.sayText("Play it")
		if played := h.drainReplyPlay(); played != "repA" {
			t.Fatalf("played = %q, want repA", played)
		}
		if n := len(h.disp.SentDMs()); n != 0 {
			t.Fatalf("dispatched %d messages, want 0", n)
		}
	})

	t.Run("explicit_verified_direct_play_pending", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 2, Complete: true}, nil
		})
		h.deliverReply("repA", "BuildA", secretBody, true)
		h.present()

		h.sayText("Read my pending reply")
		if played := h.drainReplyPlay(); played != "repA" {
			t.Fatalf("played = %q, want repA", played)
		}
		if n := len(h.disp.SentDMs()); n != 0 {
			t.Fatalf("dispatched %d messages, want 0", n)
		}
	})

	t.Run("explicit_verified_provider_reply_selection", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 2, Complete: true}, nil
		})
		h.deliverReply("repA", "BuildA", secretBody, false)
		h.deliverReply("repC", "BuildC", "BuildC note.", false)
		h.present()

		h.sayText("Any replies?")
		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				Evidence: &InputEvidence{
					Source: "openai_input_transcription",
					Text:   "play the one from BuildA",
					Final:  true,
				},
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_sender",
					Intent:             SpokenPlayIntent{Kind: SpokenPlaySender, Sender: "builda"},
				},
			}, nil
		}
		h.sayAudio()
		if played := h.drainReplyPlay(); played != "repA" {
			t.Fatalf("played = %q, want repA", played)
		}
		if n := len(h.disp.SentDMs()); n != 0 {
			t.Fatalf("dispatched %d messages, want 0", n)
		}
	})

	t.Run("audio_only_play_pending_fails_closed_even_when_zero_updates_complete", func(t *testing.T) {
		h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
			return UnreadUpdatesCount{Count: 0, Complete: true}, nil
		})
		h.deliverReply("repA", "BuildA", secretBody, false)
		h.present()

		h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{
				PendingReplyCall: &PendingReplyCall{
					ProviderToolCallID: "c_play",
					Intent:             SpokenPlayIntent{Kind: SpokenPlayPending},
				},
			}, nil
		}
		got, _ := h.sayAudio()
		if got != "" {
			t.Fatalf("unverified play_pending caption = %q, want empty", got)
		}
		if played := h.drainReplyPlay(); played != "" {
			t.Fatalf("unverified play_pending played %q, want none", played)
		}
		h.assertSafeInvariants(got, secretBody, "repA")
	})
}

type alteredNumberSynthProvider struct {
	catalogStubProvider
	spokenTranscript string
	synthCalls       int
}

func (p *alteredNumberSynthProvider) SynthesizeSpeechWithTranscript(_ context.Context, _, _ string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	p.synthCalls++
	if frameCount <= 0 {
		frameCount = 2
	}
	frames := make([][]byte, frameCount)
	for i := range frames {
		frames[i] = make([]byte, format.BytesPerFrame())
	}
	return frames, p.spokenTranscript, nil
}

// TestSpokenPlay_UpdatesNav_ExactVerificationBlocksAlteredSpokenNumber proves
// that verified Updates count outcomes run through exact transcript
// verification so an altered spoken number is never released as audio.
func TestSpokenPlay_UpdatesNav_ExactVerificationBlocksAlteredSpokenNumber(t *testing.T) {
	prov := &alteredNumberSynthProvider{
		spokenTranscript: "You have five unread updates. Open Updates to choose a card.",
	}
	disp := NewSimDispatcher(defaultTestAgents())
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:          "vs_updates_exact_verify",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	sess.SetSpokenPlayAllowed(true)
	sess.SetProactiveAllowed(true)
	ready := helloForCatalogTest(sess, []string{CapabilityPlayRetryV1, CapabilityProactive}, true)
	sess.SetUnreadUpdatesCounter(func(context.Context) (UnreadUpdatesCount, error) {
		return UnreadUpdatesCount{Count: 2, Complete: true}, nil
	})
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceActive, MicState: MicStateOnDevice,
	}); err != nil {
		t.Fatal(err)
	}
	sess.DrainOutboundOrdered()

	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "u_num", StreamID: 1,
		Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_u_num", "read pending updates"); err != nil {
		t.Fatal(err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "u_num", StreamID: 1,
		Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatal(err)
	}

	items := sess.DrainOutboundOrdered()
	if prov.synthCalls == 0 {
		t.Fatal("SynthesizeSpeechWithTranscript was not invoked; exact verification bypassed")
	}
	var captions []string
	for _, it := range items {
		if it.Frame != nil {
			t.Fatal("altered-number audio frame was released")
		}
		switch m := it.Message.(type) {
		case PlaybackStartMessage:
			t.Fatalf("altered-number playback started: %+v", m)
		case CaptionUpdateMessage:
			if m.Speaker == CaptionSpeakerAssistant {
				captions = append(captions, m.Text)
			}
		}
	}
	want := "You have two unread updates. Open Updates to choose a card."
	if len(captions) != 2 || captions[0] != want || captions[1] != AudioUnavailableText {
		t.Fatalf("captions = %q, want [%q %q]", captions, want, AudioUnavailableText)
	}
	if n := len(disp.SentDMs()); n != 0 {
		t.Fatalf("dispatched %d messages, want 0", n)
	}
}

// TestSpokenPlay_AudioOnlyGemini_AccessRevokedDuringCounterLookup verifies that
// reply sender access is checked after the unlocked Updates counter lookup so a
// sender revoked while the counter runs is never named or played.
func TestSpokenPlay_AudioOnlyGemini_AccessRevokedDuringCounterLookup(t *testing.T) {
	const secretBody = "REVOKED_MID_LOOKUP_SECRET"
	for _, kind := range []SpokenPlayIntentKind{SpokenPlayList, SpokenPlayPending} {
		t.Run(map[SpokenPlayIntentKind]string{SpokenPlayList: "list", SpokenPlayPending: "play_pending"}[kind], func(t *testing.T) {
			allowed := true
			h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
				// Simulate revocation occurring while s.mu is released during
				// the Updates counter lookup.
				allowed = false
				return UnreadUpdatesCount{Count: 0, Complete: true}, nil
			})
			h.sess.SetAccessChecker(func(_ context.Context, senderAgentID string) bool {
				return senderAgentID == "agent-builda" && allowed
			})
			h.deliverReply("repA", "BuildA", secretBody, true)
			h.present()

			h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{
					PendingReplyCall: &PendingReplyCall{
						ProviderToolCallID: "c_revoked",
						Intent:             SpokenPlayIntent{Kind: kind},
					},
				}, nil
			}
			got, _ := h.sayAudio()
			if kind == SpokenPlayPending {
				if got != "" {
					t.Fatalf("unverified play_pending caption = %q, want empty", got)
				}
			} else if got != "You have no pending replies." {
				t.Fatalf("caption = %q, want %q", got, "You have no pending replies.")
			}
			if strings.Contains(got, "BuildA") {
				t.Fatalf("revoked sender BuildA was named after unlocked lookup: %q", got)
			}
			if played := h.drainReplyPlay(); played != "" {
				t.Fatalf("revoked reply %q was played after unlocked lookup", played)
			}
			h.assertSafeInvariants(got, secretBody, "repA")
		})
	}
}

// TestSpokenPlay_SubjectChangeFencesPriorReplySelection verifies that an
// Updates navigation turn or a competing-source clarification clears/fences any
// previously presented reply list so ambiguous "play it" / ordinal follow-ups
// clarify without playing or naming the old reply, while preserving the pending
// card and allowing an explicit fresh reply list -> "Play it" afterward.
func TestSpokenPlay_SubjectChangeFencesPriorReplySelection(t *testing.T) {
	const secretBody = "RESTORED_REPLY_BODY_FENCED"

	modes := []struct {
		name      string
		intervene func(h *updatesRoutingHarness) string
		wantMid   string
	}{
		{
			name: "updates_nav_text",
			intervene: func(h *updatesRoutingHarness) string {
				got, _ := h.sayText("Read pending updates")
				return got
			},
			wantMid: "You have one unread update. Open Updates to choose a card.",
		},
		{
			name: "updates_nav_audio_only",
			intervene: func(h *updatesRoutingHarness) string {
				h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
					return ProviderPlan{
						PendingReplyCall: &PendingReplyCall{
							ProviderToolCallID: "c_nav_mid",
							Intent:             SpokenPlayIntent{Kind: SpokenPlayUpdatesNav},
						},
					}, nil
				}
				got, _ := h.sayAudio()
				h.provider.planFn = nil
				return got
			},
			wantMid: "Open Updates to choose a card.",
		},
		{
			name: "competing_source_clarification",
			intervene: func(h *updatesRoutingHarness) string {
				h.provider.planFn = func(UtteranceRequest) (ProviderPlan, error) {
					return ProviderPlan{
						PendingReplyCall: &PendingReplyCall{
							ProviderToolCallID: "c_mixed_mid",
							Intent:             SpokenPlayIntent{Kind: SpokenPlayList},
						},
					}, nil
				}
				got, _ := h.sayAudio()
				h.provider.planFn = nil
				return got
			},
			wantMid: "Do you mean Updates or replies in Requests?",
		},
	}

	followUps := []string{"Play it", "Play the first one"}

	for _, mode := range modes {
		for _, followUp := range followUps {
			t.Run(mode.name+"/"+followUp, func(t *testing.T) {
				h := newUpdatesRoutingHarness(t, true, func(context.Context) (UnreadUpdatesCount, error) {
					return UnreadUpdatesCount{Count: 1, Complete: true}, nil
				})
				h.deliverReply("repA", "BuildA", secretBody, true)
				h.present()

				// Turn 1: list the restored reply so spokenPresented holds repA.
				listCap, _ := h.sayText("Any replies?")
				if listCap != "You still have one reply from BuildA waiting. Say 'play it' to hear it." {
					t.Fatalf("turn 1 list caption = %q", listCap)
				}
				if played := h.drainReplyPlay(); played != "" {
					t.Fatalf("turn 1 list played %q", played)
				}

				// Turn 2: subject changes via Updates navigation or competing-source clarification.
				midCap := mode.intervene(h)
				if midCap != mode.wantMid {
					t.Fatalf("turn 2 caption = %q, want %q", midCap, mode.wantMid)
				}
				if played := h.drainReplyPlay(); played != "" {
					t.Fatalf("turn 2 played %q", played)
				}

				// Turn 3: ambiguous follow-up must clarify without playing or naming BuildA.
				got, _ := h.sayText(followUp)
				if got != "Do you mean Updates or replies in Requests?" {
					t.Fatalf("turn 3 (%q) caption = %q, want clarification", followUp, got)
				}
				if strings.Contains(got, "BuildA") {
					t.Fatalf("turn 3 (%q) named old reply sender BuildA: %q", followUp, got)
				}
				if played := h.drainReplyPlay(); played != "" {
					t.Fatalf("turn 3 (%q) played stale reply %q", followUp, played)
				}
				h.assertSafeInvariants(got, secretBody, "repA")

				// Turn 4 & 5: pending card is preserved and an explicit fresh
				// reply list -> "Play it" positive control succeeds.
				freshList, _ := h.sayText("Any replies?")
				if freshList != "You still have one reply from BuildA waiting. Say 'play it' to hear it." {
					t.Fatalf("turn 4 fresh list caption = %q", freshList)
				}
				h.sayText("Play it")
				if played := h.drainReplyPlay(); played != "repA" {
					t.Fatalf("turn 5 fresh Play it played %q, want repA", played)
				}
				if n := len(h.disp.SentDMs()); n != 0 {
					t.Fatalf("dispatched %d messages, want 0", n)
				}
			})
		}
	}
}
