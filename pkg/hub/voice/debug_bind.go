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
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// bindDebugCapture attaches the owner's capture sink to sess only when the
// current connection negotiated debug_transcript_v1 and the gate is open, and
// detaches it otherwise (a retained session reconnecting without the
// capability must stop capturing). The sink re-checks the gate on every write.
// It runs after HandleHello, so DebugTranscriptNegotiated reflects this epoch.
func (h *Handler) bindDebugCapture(sess *voiceproto.Session, deps DebugCaptureDeps, ok bool, ownerUserID string) {
	if sess == nil {
		return
	}
	if !ok || ownerUserID == "" || !sess.DebugTranscriptNegotiated() || !deps.DebugTranscriptGateEnabled() {
		sess.SetDebugTranscriptSink(nil, nil)
		return
	}
	st := deps.DebugCaptureStore()
	if st == nil {
		sess.SetDebugTranscriptSink(nil, nil)
		return
	}
	sess.SetDebugTranscriptSink(st.Sink(ownerUserID, deps.DebugTranscriptGateEnabled), nil)
}

// recheckStanding wraps Deps.RecheckStanding. Any non-allowed result
// permanently stops the owner's active debug capture; recovering standing does
// not resume it, so the owner must Start a new capture (explicit opt-in again).
// The wire stop reason claims only what the result proves: standing_revoked
// for a revoked or forbidden account, experiment_disabled for a disabled
// experiment, and no reason for anything uncertain (an expired token or a
// failed recheck).
func (h *Handler) recheckStanding(ctx context.Context, snap AuthSnapshot) StandingResult {
	res := h.deps.RecheckStanding(ctx, snap)
	if res != StandingAllowed && snap.UserID != "" {
		if d, ok := h.deps.(DebugCaptureDeps); ok {
			if st := d.DebugCaptureStore(); st != nil {
				st.RevokeWithReason(snap.UserID, standingStopReason(res))
			}
		}
	}
	return res
}

func standingStopReason(res StandingResult) voiceproto.DebugTranscriptStopReason {
	switch res {
	case StandingRevoked, StandingForbidden:
		return voiceproto.DebugStopReasonStandingRevoked
	case StandingExperimentDisabled:
		return voiceproto.DebugStopReasonExperimentDisabled
	default:
		return voiceproto.DebugStopReasonNone
	}
}

// debugStateFrame derives the debug.transcript.state payload for owner from
// the store. Active frames carry the capture cutoff and never a stop reason;
// inactive frames carry the closed wire reason of the latest stop, if any.
func debugStateFrame(st *DebugCaptureStore, owner string) (active bool, captureExpiresAt string, reason voiceproto.DebugTranscriptStopReason) {
	status := st.Status(owner)
	if status.Active && status.CaptureExpiresAt != nil {
		return true, *status.CaptureExpiresAt, voiceproto.DebugStopReasonNone
	}
	return false, "", st.StopWireReason(owner)
}

// runDebugStateEmitter keeps the owner's browser capture indicator
// Hub-authoritative: it emits the current state once on ready and then every
// lifecycle event in order, on the connection's epoch, until ctx ends. It emits
// nothing unless the session negotiated debug_transcript_v1 and the gate is
// open. Consecutive identical states are not re-sent, and an event is never
// published into a later epoch (the epoch is checked atomically at emission).
func (h *Handler) runDebugStateEmitter(ctx context.Context, sess *voiceproto.Session, deps DebugCaptureDeps, ownerUserID string, epoch uint64) {
	if sess == nil || ownerUserID == "" || !sess.DebugTranscriptNegotiated() || !deps.DebugTranscriptGateEnabled() {
		return
	}
	st := deps.DebugCaptureStore()
	if st == nil {
		return
	}
	// Subscribe before the baseline read so no transition falls in the gap.
	sub, unsub := st.SubscribeState(ownerUserID)
	defer unsub()
	var last *DebugStateEvent
	emit := func(ev DebugStateEvent) {
		if last != nil && *last == ev {
			return
		}
		ok, err := sess.EmitDebugTranscriptStateAtEpoch(epoch, ev.Active, ev.CaptureExpiresAt, "", ev.StopReason)
		if err == nil && ok {
			last = &ev
		}
	}
	a, exp, reason := debugStateFrame(st, ownerUserID)
	emit(DebugStateEvent{Active: a, CaptureExpiresAt: exp, StopReason: reason})
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Signal():
			for _, ev := range sub.Drain() {
				emit(ev)
			}
		}
	}
}
