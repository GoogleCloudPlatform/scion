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

// recheckStanding wraps Deps.RecheckStanding. Any loss of standing permanently
// revokes the owner's active debug capture; recovering standing does not
// resume it, so the owner must Start a new capture (explicit opt-in again).
func (h *Handler) recheckStanding(ctx context.Context, snap AuthSnapshot) StandingResult {
	res := h.deps.RecheckStanding(ctx, snap)
	if res != StandingAllowed && snap.UserID != "" {
		if d, ok := h.deps.(DebugCaptureDeps); ok {
			if st := d.DebugCaptureStore(); st != nil {
				st.RevokeStanding(snap.UserID)
			}
		}
	}
	return res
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
// Hub-authoritative: it emits the current state once on ready and then after
// each lifecycle change, on the connection's epoch, until ctx ends. It emits
// nothing unless the session negotiated debug_transcript_v1 and the gate is
// open. Consecutive identical states are not re-sent.
func (h *Handler) runDebugStateEmitter(ctx context.Context, sess *voiceproto.Session, deps DebugCaptureDeps, ownerUserID string, epoch uint64) {
	if sess == nil || ownerUserID == "" || !sess.DebugTranscriptNegotiated() || !deps.DebugTranscriptGateEnabled() {
		return
	}
	st := deps.DebugCaptureStore()
	if st == nil {
		return
	}
	sig, unsub := st.SubscribeState(ownerUserID)
	defer unsub()
	type sent struct {
		active bool
		exp    string
		reason voiceproto.DebugTranscriptStopReason
	}
	var last *sent
	emit := func() {
		if sess.Epoch() != epoch {
			return
		}
		a, exp, reason := debugStateFrame(st, ownerUserID)
		cur := sent{a, exp, reason}
		if last != nil && *last == cur {
			return
		}
		last = &cur
		_ = sess.EmitDebugTranscriptState(a, exp, "", reason)
	}
	emit()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sig:
			emit()
		}
	}
}
