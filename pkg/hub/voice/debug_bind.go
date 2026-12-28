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
				st.Revoke(snap.UserID)
			}
		}
	}
	return res
}
