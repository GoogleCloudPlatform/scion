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
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Synthetic burst / lease / revocation fixtures for the proactive scheduler.
// They pin the scheduler-side invariants that a future arrival-cue emission
// must sit behind: one admission per rate budget, and zero synthesis and zero
// emission once the lease, experiment or source access is gone. They use only
// the in-process synthesis mock; no provider is contacted.

// arrivalFaultLeaseStore injects lease-store failures at the storage boundary.
type arrivalFaultLeaseStore struct {
	ContinuityStore
	failVerify bool
}

func (f *arrivalFaultLeaseStore) VerifyPlaybackLease(ctx context.Context, owner, device string, gen int64) (bool, error) {
	if f.failVerify {
		return false, errors.New("injected")
	}
	return f.ContinuityStore.VerifyPlaybackLease(ctx, owner, device, gen)
}

// requireNoEmission asserts the session emitted no playback.start and no audio
// frames. Synthesis is asserted separately by requireNoSynthesis.
func requireNoEmission(t *testing.T, h *parityHarness) {
	t.Helper()
	starts, _, _, frames := countOutboundKinds(h.rec.Session.DrainOutboundOrdered())
	require.Zero(t, starts, "no playback.start may be emitted")
	require.Zero(t, frames, "no audio frames may be emitted")
}

func requireNoSynthesis(t *testing.T, h *parityHarness) {
	t.Helper()
	calls, _, _ := h.mock.snapshot()
	require.Zero(t, calls, "no provider synthesis may occur")
}

// takeOverLease makes another device the playback lease owner.
func takeOverLease(t *testing.T, h *parityHarness) {
	t.Helper()
	ctx := context.Background()
	cont, err := h.cs.AttachOrCreateContinuation(ctx, h.ownerID, "", "vd_other_1", "hub-1", time.Hour)
	require.NoError(t, err)
	other := newPlaybackLeaseController(h.cs, h.ownerID, "vd_other_1", "vi_other_1", cont.Continuation.ID, "hub-1", 15*time.Second, h.clock, nil, nil)
	acquired, _, err := other.Claim(ctx, true)
	require.NoError(t, err)
	require.True(t, acquired)
}

func TestProactiveArrivalCueFixtures(t *testing.T) {
	ctx := context.Background()

	t.Run("positive_control_single_arrival_speaks_once", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)

		h.requireSpokeOnce(t)
		require.Empty(t, h.sched.GateReasonCounts())
	})

	t.Run("burst_distinct_topics_collapse_into_one_digest_admission", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		for _, topic := range []string{"a", "b", "c", "d", "e"} {
			h.seedUpdateWithTopic(topic, "Update "+topic, h.clock())
		}
		h.advance(2 * time.Second)

		require.True(t, h.sched.EvaluateAndSpeak(ctx))
		items := h.rec.Session.DrainOutboundOrdered()
		starts, _, _, _ := countSpeechOutbound(items)
		require.Equal(t, 1, starts)
		cues, _ := countArrivalCueStreams(items)
		require.Equal(t, 1, cues, "one arrival cue for the burst")

		// The admission is a digest offer, not a single-update speech.
		ownerUID := uuid.MustParse(h.ownerID)
		offers, err := h.client.VoiceProactiveRateEvent.Query().
			Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID), voiceproactiverateevent.KindEQ(voiceproactiverateevent.KindDigestOffer)).
			All(ctx)
		require.NoError(t, err)
		require.Len(t, offers, 1)
		require.Nil(t, offers[0].UpdateID)
		singles, err := h.client.VoiceProactiveRateEvent.Query().
			Where(voiceproactiverateevent.OwnerUserIDEQ(ownerUID), voiceproactiverateevent.KindEQ(voiceproactiverateevent.KindSingleUpdate)).
			Count(ctx)
		require.NoError(t, err)
		require.Zero(t, singles)

		// Keep polling through the rest of the burst: no second admission.
		for i := 0; i < 5; i++ {
			h.advance(300 * time.Millisecond)
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
		}
		starts, _, _, _ = countOutboundKinds(h.rec.Session.DrainOutboundOrdered())
		require.Zero(t, starts, "burst must not start a second playback")
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls, "burst must synthesize once")
	})

	t.Run("burst_after_admission_is_rate_limited_with_zero_extra_synthesis", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)
		h.requireSpokeOnce(t)

		// Settle the active speech so the scheduler is free, then a new
		// arrival lands inside the one-per-minute budget.
		h.sched.InterruptActive(ctx, "test")
		h.seedUpdateWithTopic("later", "Second arrival", h.clock())
		h.advance(2 * time.Second)
		for i := 0; i < 4; i++ {
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			h.advance(300 * time.Millisecond)
		}
		calls, _, _ := h.mock.snapshot()
		require.Equal(t, 1, calls, "rate-limited burst must not synthesize again")
		counts := h.sched.GateReasonCounts()
		require.Equal(t, int64(4), counts[GateReasonRateLimited.String()])
	})

	t.Run("lease_loss_before_evaluate", func(t *testing.T) {
		cases := []struct {
			name   string
			setup  func(t *testing.T, h *parityHarness)
			reason ProactiveGateReason
		}{
			{"released", func(t *testing.T, h *parityHarness) {
				_, _ = h.leaseCtrl.Release(ctx)
			}, GateReasonLeaseNotOwner},
			{"taken_over_by_other_device", func(t *testing.T, h *parityHarness) {
				takeOverLease(t, h)
			}, GateReasonLeaseVerifyFailed},
			{"verify_storage_failure", func(t *testing.T, h *parityHarness) {
				h.leaseCtrl.store = &arrivalFaultLeaseStore{ContinuityStore: h.cs, failVerify: true}
			}, GateReasonLeaseVerifyFailed},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				h := newParityHarness(t, "gemini", false, "")
				h.seedUpdate("Build blocked", h.clock())
				h.advance(2 * time.Second)
				c.setup(t, h)

				require.False(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, map[string]int64{c.reason.String(): 1}, h.sched.GateReasonCounts())
				requireNoSynthesis(t, h)
				requireNoEmission(t, h)
			})
		}
	})

	t.Run("degraded_lease_after_failed_verify_refuses_next_cycle", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)
		h.leaseCtrl.store = &arrivalFaultLeaseStore{ContinuityStore: h.cs, failVerify: true}

		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		require.False(t, h.sched.EvaluateAndSpeak(ctx))
		// The first cycle fails verification and degrades the controller; the
		// second is refused by the status check.
		require.Equal(t, map[string]int64{
			GateReasonLeaseVerifyFailed.String(): 1,
			GateReasonLeaseDegraded.String():     1,
		}, h.sched.GateReasonCounts())
		requireNoSynthesis(t, h)
		requireNoEmission(t, h)
	})

	// Revocation lands after the pre-synthesis source check, so synthesis has
	// already happened; the pre-frame re-verification must still keep every
	// frame and playback.start from being emitted.
	t.Run("mid_cycle_revocation_emits_nothing", func(t *testing.T) {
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
			{"device_muted", func(t *testing.T, h *parityHarness) {
				perm, err := h.ps.GetDevicePermission(ctx, h.ownerID, h.installationID)
				require.NoError(t, err)
				perm.Muted = true
				_, err = h.ps.SaveDevicePermission(ctx, perm, perm.Revision)
				require.NoError(t, err)
			}},
			{"lease_taken_over", func(t *testing.T, h *parityHarness) {
				takeOverLease(t, h)
			}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				h := newParityHarness(t, "gemini", false, "")
				u := h.seedUpdate("Build blocked", h.clock())
				h.advance(2 * time.Second)
				// Revoke after the pre-synthesis source check passed, before
				// the re-verification that precedes frame release.
				h.mu.Lock()
				h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
					if callNum == 1 {
						c.revoke(t, h)
					}
				}
				h.mu.Unlock()

				require.False(t, h.sched.EvaluateAndSpeak(ctx))
				requireNoEmission(t, h)
				require.False(t, h.sched.IsBusy(), "scheduler must not stay wedged")
				got, err := h.ps.GetUpdate(ctx, h.ownerID, u.ID)
				require.NoError(t, err)
				require.NotEqual(t, store.VoiceProactiveStatusClaiming, got.DeliveryStatus)
				require.NotEqual(t, store.VoiceProactiveStatusSpoken, got.DeliveryStatus)
			})
		}
	})

	t.Run("experiment_off_before_evaluate_zero_synthesis", func(t *testing.T) {
		h := newParityHarness(t, "gemini", false, "")
		h.seedUpdate("Build blocked", h.clock())
		h.advance(2 * time.Second)
		h.mu.Lock()
		h.expEnabled = false
		h.mu.Unlock()

		for i := 0; i < 3; i++ {
			require.False(t, h.sched.EvaluateAndSpeak(ctx))
		}
		require.Equal(t, map[string]int64{GateReasonExperimentOff.String(): 3}, h.sched.GateReasonCounts())
		requireNoSynthesis(t, h)
		requireNoEmission(t, h)
	})
}
