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

import "context"

// SynthesisPurpose is a trusted, Hub-internal classification attached to the
// context passed to Provider.SynthesizeSpeech by Session. It allows providers
// to positively distinguish local-only receipt playback from fresh remote
// synthesis work (delayed replies, text-planned clarifications, offers) without
// changing the 3-method Provider interface.
type SynthesisPurpose string

const (
	SynthesisPurposeUnspecified     SynthesisPurpose = ""
	SynthesisPurposeReceipt         SynthesisPurpose = "receipt"
	SynthesisPurposeClarification   SynthesisPurpose = "clarification"
	SynthesisPurposeDelayedReply    SynthesisPurpose = "delayed_reply"
	SynthesisPurposeCue             SynthesisPurpose = "cue"
	SynthesisPurposeOffer           SynthesisPurpose = "offer"
	SynthesisPurposeCatchupRecap    SynthesisPurpose = "catchup_recap"
	SynthesisPurposeProactiveUpdate SynthesisPurpose = "proactive_update"
	// SynthesisPurposeExactRecall marks exact quote readback. It is served only
	// from the provider audio cached for the read answer, together with its
	// output transcript: a cache miss, missing-audio marker or replay is
	// unavailable and never reaches canonical or isolated synthesis.
	SynthesisPurposeExactRecall SynthesisPurpose = "exact_recall"
)

// IsFreshRemoteWork reports whether p positively identifies fresh remote speech
// synthesis work rather than local-only receipt playback or cues.
func (p SynthesisPurpose) IsFreshRemoteWork() bool {
	switch p {
	case SynthesisPurposeClarification, SynthesisPurposeDelayedReply, SynthesisPurposeOffer, SynthesisPurposeCatchupRecap, SynthesisPurposeProactiveUpdate:
		return true
	default:
		return false
	}
}

type synthesisPurposeKey struct{}

// WithSynthesisPurpose attaches an explicit trusted SynthesisPurpose to ctx.
func WithSynthesisPurpose(ctx context.Context, purpose SynthesisPurpose) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, synthesisPurposeKey{}, purpose)
}

// SynthesisPurposeFromContext returns the trusted SynthesisPurpose attached to
// ctx, or SynthesisPurposeUnspecified if none was set.
func SynthesisPurposeFromContext(ctx context.Context) SynthesisPurpose {
	if ctx == nil {
		return SynthesisPurposeUnspecified
	}
	if p, ok := ctx.Value(synthesisPurposeKey{}).(SynthesisPurpose); ok {
		return p
	}
	return SynthesisPurposeUnspecified
}

// LocalSpeechDiscarder is an optional interface implemented by providers that
// cache receipt or clarification audio locally between RespondToReceipt /
// PlanUtterance and SynthesizeSpeech. Session calls DiscardLocalSpeech when
// speech playback is skipped (barge-in, presence away, queued turn, cancel,
// or disconnect) so unused cached audio is invalidated and zeroed immediately.
type LocalSpeechDiscarder interface {
	DiscardLocalSpeech(refID string)
}

func discardLocalSpeech(p Provider, refID string) {
	if p == nil || refID == "" {
		return
	}
	if d, ok := p.(LocalSpeechDiscarder); ok {
		d.DiscardLocalSpeech(refID)
	}
}
