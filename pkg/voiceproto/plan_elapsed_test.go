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
	"sync"
	"testing"
	"time"
)

// clockedFailProvider advances a fake clock while "planning" and then fails
// with a phase-tagged error.
type clockedFailProvider struct {
	advance func(time.Duration)
	phase   PlanPhase
}

func (p *clockedFailProvider) PlanUtterance(context.Context, UtteranceRequest) (ProviderPlan, error) {
	p.advance(12345 * time.Millisecond)
	return ProviderPlan{}, &PlanPhaseError{Phase: p.phase, Source: TimeoutSourceOpDeadline, DeadlineMS: 30000, Err: context.DeadlineExceeded}
}

func (p *clockedFailProvider) RespondToReceipt(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{}, nil
}

func (p *clockedFailProvider) SynthesizeSpeech(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
	return nil, nil
}

func TestHandleInputEnd_PlanningErrorReportsElapsedSinceInputEnd(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	prov := &clockedFailProvider{advance: advance, phase: PlanPhaseFirstRead}
	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_elapsed", Clock: clock})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "u1", StreamID: 1,
		Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req1", "hello"); err != nil {
		t.Fatal(err)
	}
	// Time spent talking before input.end must NOT count toward elapsed.
	advance(7 * time.Second)

	err = sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "u1", StreamID: 1,
		Disposition: InputDispositionCommit, Reason: InputEndStop,
	})
	var pse *ProviderStageError
	if !errors.As(err, &pse) {
		t.Fatalf("err = %v, want ProviderStageError", err)
	}
	if pse.Stage != ErrorStagePlanning {
		t.Fatalf("Stage = %q", pse.Stage)
	}
	if pse.ElapsedSinceInputEnd != 12345*time.Millisecond {
		t.Fatalf("ElapsedSinceInputEnd = %v, want 12.345s measured from input.end", pse.ElapsedSinceInputEnd)
	}
	if pse.InputEndReason != InputEndStop {
		t.Fatalf("InputEndReason = %q, want stop", pse.InputEndReason)
	}
	var pe *PlanPhaseError
	if !errors.As(err, &pe) || pe.Phase != PlanPhaseFirstRead {
		t.Fatalf("phase not preserved through ProviderStageError: %v", err)
	}
}
