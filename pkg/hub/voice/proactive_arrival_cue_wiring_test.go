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

//go:build !no_sqlite

package voice

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// countArrivalCueStreams counts nonverbal arrival-cue streams and their
// frames. Speech playback is counted separately by countSpeechOutbound.
func countArrivalCueStreams(items []voiceproto.OutboundItem) (streams, frames int) {
	for _, it := range items {
		if it.Frame != nil {
			if it.Frame.Flags&voiceproto.FrameFlagCue != 0 {
				frames++
			}
			continue
		}
		if m, ok := it.Message.(voiceproto.PlaybackStartMessage); ok && m.Kind == voiceproto.PlaybackKindCue {
			streams++
		}
	}
	return
}

// countSpeechOutbound is countOutboundKinds restricted to speech playback:
// nonverbal arrival-cue streams are excluded. Use it for positive assertions;
// keep countOutboundKinds (all streams) for silence assertions.
func countSpeechOutbound(items []voiceproto.OutboundItem) (starts, ends, captions, audioFrames int) {
	cueGen := map[uint64]bool{}
	for _, it := range items {
		if m, ok := it.Message.(voiceproto.PlaybackStartMessage); ok && m.Kind == voiceproto.PlaybackKindCue {
			cueGen[m.Generation] = true
		}
	}
	for _, it := range items {
		if it.Frame != nil {
			if it.Frame.Flags&voiceproto.FrameFlagCue == 0 {
				audioFrames++
			}
			continue
		}
		switch m := it.Message.(type) {
		case voiceproto.PlaybackStartMessage:
			if m.Kind != voiceproto.PlaybackKindCue {
				starts++
			}
		case voiceproto.PlaybackEndMessage:
			if !cueGen[m.Generation] {
				ends++
			}
		case voiceproto.CaptionUpdateMessage:
			captions++
		}
	}
	return
}

// cueAndSpeechStartIndex returns the index of the first cue playback.start and of the first
// non-cue playback.start (-1 when absent).
func cueAndSpeechStartIndex(items []voiceproto.OutboundItem) (cue, speech int) {
	cue, speech = -1, -1
	for i, it := range items {
		m, ok := it.Message.(voiceproto.PlaybackStartMessage)
		if !ok {
			continue
		}
		if m.Kind == voiceproto.PlaybackKindCue {
			if cue < 0 {
				cue = i
			}
		} else if speech < 0 {
			speech = i
		}
	}
	return
}

func TestProactiveArrivalCueWiring(t *testing.T) {
	ctx := context.Background()

	t.Run("single_arrival_one_cue_then_one_speech", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, cueFrames := countArrivalCueStreams(items)
		require.Equal(t, 1, cues)
		require.Greater(t, cueFrames, 0)
		starts, _, _, frames := countSpeechOutbound(items)
		require.Equal(t, 1, starts)
		require.Greater(t, frames, 0)
		cueAt, speechAt := cueAndSpeechStartIndex(items)
		require.Less(t, cueAt, speechAt, "cue must precede speech")
		requireCueEndsBeforeSpeechStarts(t, items)
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls, "the cue must never reach the provider")
		require.Empty(t, h.sched.GateReasonCounts())
	})

	t.Run("synthesis_failure_leaves_one_cue_and_no_speech", func(t *testing.T) {
		h := newParityHarness(t, "gemini", true, "")
		u := h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues)
		starts, _, _, frames := countSpeechOutbound(items)
		require.Zero(t, starts)
		require.Zero(t, frames)
		got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
		require.NoError(t, err)
		require.Equal(t, store.VoiceProactiveStatusCardOnly, got.DeliveryStatus)
	})

	t.Run("denial_before_cue_emits_neither", func(t *testing.T) {
		cases := []struct {
			name   string
			revoke func(t *testing.T, h *parityHarness)
		}{
			{"experiment_off", func(t *testing.T, h *parityHarness) {
				h.mu.Lock()
				h.expEnabled = false
				h.mu.Unlock()
			}},
			{"source_access_revoked", func(t *testing.T, h *parityHarness) {
				h.mu.Lock()
				h.accessResult.Allowed = false
				h.mu.Unlock()
			}},
			{"account_disabled", func(t *testing.T, h *parityHarness) {
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) { p.Enabled = false })
			}},
			{"lease_taken_over", func(t *testing.T, h *parityHarness) {
				// Another device claims the playback lease.
				cont, err := h.cs.AttachOrCreateContinuation(ctx, h.ownerID, "", "vd_other_1", "hub-1", time.Hour)
				require.NoError(t, err)
				other := newPlaybackLeaseController(h.cs, h.ownerID, "vd_other_1", "vi_other_1", cont.Continuation.ID, "hub-1", 15*time.Second, h.clock, nil, nil)
				acquired, _, err := other.Claim(ctx, true)
				require.NoError(t, err)
				require.True(t, acquired)
			}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				h := newParityHarness(t, "gemini", false, "")
				h.seedUpdate("Build blocked", h.clock())
				h.advance(2 * time.Second)
				// Call 1 is the pre-synthesis source check, which runs before
				// the cue revalidation (call 2).
				h.mu.Lock()
				h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
					if callNum == 1 {
						c.revoke(t, h)
					}
				}
				h.mu.Unlock()

				require.False(t, h.sched.EvaluateAndSpeak(ctx))
				items := h.rec.Session.DrainOutboundOrdered()
				cues, cueFrames := countArrivalCueStreams(items)
				require.Zero(t, cues)
				require.Zero(t, cueFrames)
				starts, _, _, frames := countOutboundKinds(items)
				require.Zero(t, starts)
				require.Zero(t, frames)
			})
		}
	})

	t.Run("revocation_after_cue_leaves_cue_only", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)
		// The harness applies a revocation to the next VerifyAccess call. Call
		// 2 is the pre-cue revalidation (which still passes), so the claim
		// revalidation (call 3) is the first to see the revocation.
		h.mu.Lock()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 2 {
				h.mu.Lock()
				h.accessResult.Allowed = false
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		h.mu.Lock()
		verifyCalls := h.verifyCalls
		h.mu.Unlock()
		require.Equal(t, 3, verifyCalls, "pre-synthesis, pre-cue and claim-phase checks must all have run")
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues)
		starts, _, _, frames := countSpeechOutbound(items)
		require.Zero(t, starts)
		require.Zero(t, frames)
		require.False(t, h.sched.IsBusy())
	})

	t.Run("burst_digest_gets_one_cue_and_no_repeat", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		for _, topic := range []string{"a", "b", "c", "d", "e"} {
			h.seedUpdateWithTopic(topic, "Update "+topic, h.clock())
		}
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues)
		starts, _, _, _ := countSpeechOutbound(items)
		require.Equal(t, 1, starts)

		for i := 0; i < 5; i++ {
			h.advance(300 * time.Millisecond)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
		}
		cues, _ = countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Zero(t, cues, "no repeat cue for the same batch")
	})

	t.Run("later_arrival_inside_window_is_coalesced", func(t *testing.T) {
		h := newParityHarness(t, "gemini", true, "")
		h.seedUpdateWithTopic("first", "First", h.clock())
		h.advance(2 * time.Second)
		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		cues, _ := countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Equal(t, 1, cues)

		// A second arrival well inside the 5s coalesce window must not chime.
		h.seedUpdateWithTopic("second", "Second", h.clock())
		h.advance(300 * time.Millisecond)
		h.sched.EvaluateAndSpeak(ctx)
		cues, _ = countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Zero(t, cues)
	})
}

// requireCueEndsBeforeSpeechStarts asserts the cue's playback.end precedes the
// first speech playback.start in the emitted order.
func requireCueEndsBeforeSpeechStarts(t *testing.T, items []voiceproto.OutboundItem) {
	t.Helper()
	cueGen := uint64(0)
	cueEnd, speechStart := -1, -1
	for i, it := range items {
		switch m := it.Message.(type) {
		case voiceproto.PlaybackStartMessage:
			if m.Kind == voiceproto.PlaybackKindCue {
				cueGen = m.Generation
			} else if speechStart < 0 {
				speechStart = i
			}
		case voiceproto.PlaybackEndMessage:
			if cueGen != 0 && m.Generation == cueGen && cueEnd < 0 {
				cueEnd = i
			}
		}
	}
	require.GreaterOrEqual(t, cueEnd, 0, "cue playback.end must be emitted")
	require.GreaterOrEqual(t, speechStart, 0, "speech playback.start must be emitted")
	require.Less(t, cueEnd, speechStart, "cue must end before speech starts")
}

func TestProactiveArrivalCueWiringDigestAndCategories(t *testing.T) {
	ctx := context.Background()

	t.Run("history_only_digest_speaks_without_cue", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Old blocker", h.clock().Add(-3*time.Minute))
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, cueFrames := countArrivalCueStreams(items)
		require.Zero(t, cues)
		require.Zero(t, cueFrames)
		starts, _, _, frames := countSpeechOutbound(items)
		require.Equal(t, 1, starts, "digest speech must be kept")
		require.Greater(t, frames, 0)
	})

	t.Run("mixed_digest_gets_one_cue_before_speech", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdateWithTopic("old", "Old blocker", h.clock().Add(-3*time.Minute))
		h.seedUpdateWithTopic("fresh", "Fresh blocker", h.clock())
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues)
		starts, _, _, _ := countSpeechOutbound(items)
		require.Equal(t, 1, starts)
		requireCueEndsBeforeSpeechStarts(t, items)
	})

	t.Run("retry_after_first_member_drops_out_does_not_rechime", func(t *testing.T) {
		h := newParityHarness(t, "gemini", true, "") // synthesis fails: the offer is not claimed
		first := h.seedUpdateWithTopic("a", "A", h.clock())
		h.seedUpdateWithTopic("b", "B", h.clock())
		h.seedUpdateWithTopic("c", "C", h.clock())
		h.advance(2 * time.Second)

		h.sched.EvaluateAndSpeak(ctx)
		cues, _ := countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Equal(t, 1, cues)

		// The first member leaves the batch and the retry lands past the
		// 5s coalesce window: the remaining identities already had their cue.
		_, err := h.ps.MarkUpdateCardOnly(ctx, h.ownerID, first.ID, h.clock())
		require.NoError(t, err)
		h.advance(6 * time.Second)
		h.sched.MarkDirty()
		h.sched.EvaluateAndSpeak(ctx)
		cues, _ = countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Zero(t, cues, "retry of the same arrivals must not chime again")
	})

	t.Run("new_arrival_after_window_chimes_again", func(t *testing.T) {
		h := newParityHarness(t, "gemini", true, "")
		h.seedUpdateWithTopic("a", "A", h.clock())
		h.advance(2 * time.Second)
		h.sched.EvaluateAndSpeak(ctx)
		cues, _ := countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Equal(t, 1, cues)

		h.seedUpdateWithTopic("b", "B", h.clock())
		h.advance(6 * time.Second)
		h.sched.MarkDirty()
		h.sched.EvaluateAndSpeak(ctx)
		cues, _ = countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Equal(t, 1, cues, "a genuinely new arrival past the window earns its own cue")
	})

	t.Run("category_removed_before_cue_emits_nothing", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)
		h.mu.Lock()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 1 { // after candidate selection, before the cue
				setPrefs(t, h, func(p *store.VoiceProactivePreferences) { p.AllowedCategories = nil })
			}
		}
		h.mu.Unlock()

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		starts, _, _, frames := countOutboundKinds(items)
		require.Zero(t, starts, "no playback.start of any kind")
		require.Zero(t, frames, "no audio frames of any kind")
		cues, _ := countArrivalCueStreams(items)
		require.Zero(t, cues)
	})

	t.Run("digest_lease_taken_over_before_cue_emits_nothing", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		for _, topic := range []string{"a", "b", "c"} {
			h.seedUpdateWithTopic(topic, "Update "+topic, h.clock())
		}
		h.advance(2 * time.Second)
		tookOver := false
		h.mu.Lock()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 3 && !tookOver { // during the digest-plan access checks, before the cue
				tookOver = true
				cont, err := h.cs.AttachOrCreateContinuation(ctx, h.ownerID, "", "vd_other_1", "hub-1", time.Hour)
				require.NoError(t, err)
				other := newPlaybackLeaseController(h.cs, h.ownerID, "vd_other_1", "vi_other_1", cont.Continuation.ID, "hub-1", 15*time.Second, h.clock, nil, nil)
				acquired, _, err := other.Claim(ctx, true)
				require.NoError(t, err)
				require.True(t, acquired)
			}
		}
		h.mu.Unlock()

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.True(t, tookOver, "the digest planning phase must have been reached")
		require.Empty(t, h.sched.GateReasonCounts(), "the pre-candidate gates passed; only the cue lease check can have refused")
		items := h.rec.Session.DrainOutboundOrdered()
		starts, _, _, frames := countOutboundKinds(items)
		require.Zero(t, starts)
		require.Zero(t, frames)
		cues, _ := countArrivalCueStreams(items)
		require.Zero(t, cues)
	})

	t.Run("digest_revocation_after_cue_leaves_cue_only", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		for _, topic := range []string{"a", "b", "c"} {
			h.seedUpdateWithTopic(topic, "Update "+topic, h.clock())
		}
		h.advance(2 * time.Second)
		h.mu.Lock()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			if callNum == 6 { // last cue-phase item check; applies to the next call
				h.mu.Lock()
				h.accessResult.Allowed = false
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		h.mu.Lock()
		calls := h.verifyCalls
		h.mu.Unlock()
		require.Equal(t, 7, calls, "plan (3) + cue revalidation (3) + first claim-phase check refused")
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues)
		starts, _, _, frames := countSpeechOutbound(items)
		require.Zero(t, starts)
		require.Zero(t, frames)
		require.False(t, h.sched.IsBusy())
	})
}

// newSchedulerWithCueMemory builds a replacement scheduler on the harness
// session, as a reconnect would, sharing the given cue memory.
func newSchedulerWithCueMemory(h *parityHarness, mem *ProactiveCueMemory) *ProactiveScheduler {
	return NewProactiveScheduler(ProactiveSchedulerConfig{
		Store:          h.ps,
		LeaseCtrl:      h.leaseCtrl,
		SessionRec:     h.rec,
		UserID:         h.ownerID,
		InstallationID: h.installationID,
		Enabled: func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.expEnabled
		},
		VerifyAccess: func(_ context.Context, _ AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
			h.mu.Lock()
			h.verifyCalls++
			callNum := h.verifyCalls
			cb := h.onVerifyAccess
			res := h.accessResult
			h.mu.Unlock()
			if cb != nil {
				cb(callNum, u)
			}
			return res, nil
		},
		Clock:         h.clock,
		QuietGate:     1500 * time.Millisecond,
		CatchUpWindow: 2 * time.Minute,
		LeaseTTL:      15 * time.Second,
		CueMemory:     mem,
	})
}

func TestProactiveArrivalCueMemoryAcrossReconnect(t *testing.T) {
	ctx := context.Background()

	// setup cues the first arrival, then interrupts admission (a rate
	// event lands after the cue, so the claim is refused) so the item stays pending.
	setup := func(t *testing.T, mem *ProactiveCueMemory) *parityHarness {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdateWithTopic("a", "A", h.clock())
		h.seedUpdateWithTopic("b", "B", h.clock())
		h.advance(2 * time.Second)
		sched := newSchedulerWithCueMemory(h, mem)
		h.mu.Lock()
		h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
			// Digest path: 2 plan checks, 2 cue-revalidation checks, then the claim.
			if callNum == 4 { // after the cue admitted, before the claim
				_, gen, _ := h.leaseCtrl.Status()
				_, err := h.client.VoiceProactiveRateEvent.Create().
					SetOwnerUserID(uuid.MustParse(h.ownerID)).
					SetKind(voiceproactiverateevent.KindSingleUpdate).
					SetLeaseGeneration(gen).
					SetClaimedAtMs(time.Now().UTC().UnixMilli() - 10_000).
					Save(ctx)
				require.NoError(t, err)
			}
		}
		h.mu.Unlock()
		require.False(t, sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues, "the first admission attempt earns one cue")
		starts, _, _, _ := countSpeechOutbound(items)
		require.Zero(t, starts, "admission was interrupted before speech")
		pending, err := h.ps.ListPendingUpdatesForSpeech(ctx, h.ownerID, 10)
		require.NoError(t, err)
		require.Len(t, pending, 2, "the interrupted items stay pending")

		// The rate window clears; the next scheduler re-authorizes from scratch.
		h.mu.Lock()
		h.onVerifyAccess = nil
		h.mu.Unlock()
		_, err = h.client.VoiceProactiveRateEvent.Delete().Exec(ctx)
		require.NoError(t, err)
		h.advance(6 * time.Second)
		return h
	}

	t.Run("shared_memory_no_repeat_cue_for_same_pending_items", func(t *testing.T) {
		mem := NewProactiveCueMemory()
		h := setup(t, mem)
		reconnected := newSchedulerWithCueMemory(h, mem)

		okk := reconnected.EvaluateAndSpeak(ctx)
		require.True(t, okk, "re-authorized speech still proceeds")
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Zero(t, cues, "no repeat cue across reconnect")
		starts, _, _, _ := countSpeechOutbound(items)
		require.Equal(t, 1, starts)
	})

	t.Run("genuinely_new_item_still_cues_after_reconnect", func(t *testing.T) {
		mem := NewProactiveCueMemory()
		h := setup(t, mem)
		h.seedUpdateWithTopic("c", "C", h.clock())
		h.advance(2 * time.Second)
		reconnected := newSchedulerWithCueMemory(h, mem)

		require.True(t, reconnected.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues, "the new arrival earns its own cue")
		starts, _, _, _ := countSpeechOutbound(items)
		require.Equal(t, 1, starts)
	})

	t.Run("private_memory_documents_the_reset", func(t *testing.T) {
		h := setup(t, NewProactiveCueMemory())
		reconnected := newSchedulerWithCueMemory(h, nil)
		require.True(t, reconnected.EvaluateAndSpeak(ctx))
		cues, _ := countArrivalCueStreams(h.rec.Session.DrainOutboundOrdered())
		require.Equal(t, 1, cues, "without shared memory a replacement scheduler chimes again")
	})
}

func TestProactiveCueMemoryBoundsAndOwnerScope(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var reg ProactiveCueMemoryRegistry
	a := reg.ForOwner("owner-a", now)
	require.Same(t, a, reg.ForOwner("owner-a", now), "same owner shares memory")
	require.NotSame(t, a, reg.ForOwner("owner-b", now), "owners are isolated")

	for i := 0; i < proactiveCueMemoryIDCap+10; i++ {
		a.remember([]string{"id-" + strconv.Itoa(i)})
	}
	require.Len(t, a.ids, proactiveCueMemoryIDCap)
	require.Len(t, a.unseen([]string{"id-0", "id-" + strconv.Itoa(proactiveCueMemoryIDCap+9)}), 1, "oldest identities are evicted; recent ones kept")

	for i := 0; i < proactiveCueMemoryOwnerCap+5; i++ {
		reg.ForOwner("o-"+strconv.Itoa(i), now.Add(time.Duration(i)*time.Second))
	}
	require.LessOrEqual(t, len(reg.owners), proactiveCueMemoryOwnerCap)
}
