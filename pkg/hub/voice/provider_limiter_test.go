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
)

type countingProvider struct{ plans int }

func (p *countingProvider) PlanUtterance(context.Context, voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.plans++
	return voiceproto.ProviderPlan{DirectReply: "ok"}, nil
}

func (p *countingProvider) RespondToReceipt(context.Context, string, voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{}, nil
}

func (p *countingProvider) SynthesizeSpeech(context.Context, string, string, voiceproto.AudioFormat, int) ([][]byte, error) {
	return nil, nil
}

// Auto-detected commits above the per-user provider-turn budget fail at
// planning without reaching the provider, and the budget is shared by every
// socket of one user but not across users.
func TestProviderLimiter_OverBudgetPlansAreRefusedBeforeTheProvider(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	reg := NewSessionRegistry(Config{
		MaxProviderTurnsPerMinute: 60,
		MaxProviderTurnsBurst:     3,
		Clock:                     func() time.Time { return now },
	})
	inner := &countingProvider{}
	wrap := func(user string) *rateLimitedProvider {
		return &rateLimitedProvider{inner: inner, registry: reg, userID: user}
	}
	socketA, socketB := wrap("user-1"), wrap("user-1")
	plan := func(p *rateLimitedProvider) error {
		_, err := p.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{Transcript: "hi"})
		return err
	}

	for i, p := range []*rateLimitedProvider{socketA, socketB, socketA} {
		if err := plan(p); err != nil {
			t.Fatalf("plan %d within burst: %v", i, err)
		}
	}
	if err := plan(socketB); !errors.Is(err, errProviderTurnRateLimited) {
		t.Fatalf("plan over burst on a second socket of the same user = %v, want errProviderTurnRateLimited", err)
	}
	if inner.plans != 3 {
		t.Fatalf("provider planned %d times, want 3 (refused call must not reach it)", inner.plans)
	}
	if err := plan(wrap("user-2")); err != nil {
		t.Fatalf("another user must have its own budget: %v", err)
	}

	now = now.Add(time.Second) // 60/min refills one token per second
	if err := plan(socketA); err != nil {
		t.Fatalf("plan after refill: %v", err)
	}
}
