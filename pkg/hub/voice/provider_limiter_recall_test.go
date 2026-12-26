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
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type recallCountingProvider struct {
	countingProvider
	reads  int
	lastID string
}

func (p *recallCountingProvider) RespondToRead(_ context.Context, id string, _ recall.Facts) (voiceproto.SpokenResponse, error) {
	p.reads++
	p.lastID = id
	return voiceproto.SpokenResponse{}, nil
}

// The limiter must neither hide RecallProvider nor TranscriptSynthesizer.
func TestProviderLimiter_RecallForwardingAndBudget(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	newReg := func() *SessionRegistry {
		return NewSessionRegistry(Config{
			MaxProviderTurnsPerMinute: 60,
			MaxProviderTurnsBurst:     1,
			Clock:                     func() time.Time { return now },
		})
	}
	ctx := context.Background()

	t.Run("wrapper_exposes_both_capabilities", func(t *testing.T) {
		var prov voiceproto.Provider = &rateLimitedProvider{inner: &recallCountingProvider{}, registry: newReg(), userID: "u"}
		if _, ok := prov.(voiceproto.RecallProvider); !ok {
			t.Fatal("rateLimitedProvider hides voiceproto.RecallProvider")
		}
		if _, ok := prov.(voiceproto.TranscriptSynthesizer); !ok {
			t.Fatal("rateLimitedProvider hides voiceproto.TranscriptSynthesizer")
		}
	})

	t.Run("forwards_and_charges_one_token", func(t *testing.T) {
		inner := &recallCountingProvider{}
		rl := &rateLimitedProvider{inner: inner, registry: newReg(), userID: "u-recall"}
		if _, err := rl.RespondToRead(ctx, "call_1", recall.Facts{}); err != nil {
			t.Fatalf("RespondToRead: %v", err)
		}
		if inner.reads != 1 || inner.lastID != "call_1" {
			t.Fatalf("inner reads=%d id=%q, want 1 call_1", inner.reads, inner.lastID)
		}
		if _, err := rl.RespondToRead(ctx, "call_2", recall.Facts{}); !errors.Is(err, errProviderTurnRateLimited) {
			t.Fatalf("over budget = %v, want errProviderTurnRateLimited", err)
		}
		if inner.reads != 1 {
			t.Fatalf("over-budget read reached inner: reads=%d", inner.reads)
		}
	})

	t.Run("inner_without_recall_errors_and_spends_no_budget", func(t *testing.T) {
		reg := newReg()
		rl := &rateLimitedProvider{inner: &countingProvider{}, registry: reg, userID: "u-norecall"}
		if _, err := rl.RespondToRead(ctx, "call_1", recall.Facts{}); err == nil || errors.Is(err, errProviderTurnRateLimited) {
			t.Fatalf("RespondToRead on non-recall inner = %v, want unsupported error", err)
		}
		if !reg.AllowProviderTurn("u-norecall") {
			t.Fatal("unsupported recall consumed the turn budget")
		}
	})

	t.Run("forwards_verified_speech_input_capability", func(t *testing.T) {
		rlDefault := &rateLimitedProvider{inner: &countingProvider{}, registry: newReg(), userID: "u-def"}
		if !rlDefault.HasVerifiedSpeechInput() {
			t.Fatal("non-reporting inner should default to HasVerifiedSpeechInput=true")
		}
		rlFalse := &rateLimitedProvider{inner: &verifiedSpeechProvider{verified: false}, registry: newReg(), userID: "u-false"}
		if rlFalse.HasVerifiedSpeechInput() {
			t.Fatal("rateLimitedProvider hid HasVerifiedSpeechInput=false")
		}
		rlTrue := &rateLimitedProvider{inner: &verifiedSpeechProvider{verified: true}, registry: newReg(), userID: "u-true"}
		if !rlTrue.HasVerifiedSpeechInput() {
			t.Fatal("rateLimitedProvider hid HasVerifiedSpeechInput=true")
		}
	})
}

type verifiedSpeechProvider struct {
	countingProvider
	verified bool
}

func (p *verifiedSpeechProvider) HasVerifiedSpeechInput() bool {
	return p.verified
}
