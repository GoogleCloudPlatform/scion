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

import "github.com/GoogleCloudPlatform/scion/pkg/voiceproto"

// ProactiveCatchupRecapBatchDecision classifies whether an eligible grouped
// proactive catch-up recap batch may proceed or must be suppressed fail-closed
// without downgrading to a digest offer or individual proactive reads.
type ProactiveCatchupRecapBatchDecision struct {
	// Allowed is true only when the session currently holds a negotiated
	// CapabilityProactiveCatchupRecapV1 grant on its active connection epoch.
	Allowed bool
	// Suppressed is true when the batch was withheld fail-closed because
	// CapabilityProactiveCatchupRecapV1 is not negotiated.
	Suppressed bool
	// SuppressDowngrade is true whenever Suppressed is true, indicating that
	// this batch must not fall back to a digest offer or individual reads.
	SuppressDowngrade bool
}

// GateProactiveCatchupRecapBatch evaluates fail-closed capability eligibility
// for a grouped proactive catch-up recap batch before any rendering, claim,
// caption, or audio frame emission. When sess is nil or has not negotiated
// CapabilityProactiveCatchupRecapV1 on the active connection epoch, it returns
// Allowed=false, Suppressed=true, SuppressDowngrade=true so callers withhold
// the batch without downgrading to digest or individual single-item speech.
func GateProactiveCatchupRecapBatch(sess *voiceproto.Session) ProactiveCatchupRecapBatchDecision {
	if sess == nil || !sess.ProactiveCatchupRecapNegotiated() {
		return ProactiveCatchupRecapBatchDecision{
			Allowed:           false,
			Suppressed:        true,
			SuppressDowngrade: true,
		}
	}
	return ProactiveCatchupRecapBatchDecision{
		Allowed: true,
	}
}

// RunProactiveCatchupRecapIfNegotiated runs fn only when sess currently holds
// a negotiated CapabilityProactiveCatchupRecapV1 grant on its active
// connection epoch. When not negotiated, fn is never invoked — suppressing
// grouped recap before render, claim, caption, or audio frames — and the
// returned decision marks Suppressed=true and SuppressDowngrade=true so the
// batch is not downgraded to a digest offer or individual reads.
func RunProactiveCatchupRecapIfNegotiated(
	sess *voiceproto.Session,
	fn func() error,
) (ProactiveCatchupRecapBatchDecision, error) {
	dec := GateProactiveCatchupRecapBatch(sess)
	if !dec.Allowed {
		return dec, nil
	}
	if fn == nil {
		return dec, nil
	}
	return dec, fn()
}
