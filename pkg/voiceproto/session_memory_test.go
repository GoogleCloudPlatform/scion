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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

type memoryTestProvider struct {
	mu         sync.Mutex
	planFn     func(ctx context.Context, req UtteranceRequest) (ProviderPlan, error)
	synthFn    func(ctx context.Context, refID string, text string, format AudioFormat, frameCount int) ([][]byte, error)
	refreshed  []memory.MemorySnapshot
	synthCalls int
}

func (p *memoryTestProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	if p.planFn != nil {
		return p.planFn(ctx, req)
	}
	return ProviderPlan{}, nil
}

func (p *memoryTestProvider) RespondToReceipt(_ context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{Text: "Okay, I sent that.", FrameCount: 2}, nil
}

func (p *memoryTestProvider) SynthesizeSpeech(ctx context.Context, refID string, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	p.mu.Lock()
	p.synthCalls++
	fn := p.synthFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, refID, text, format, frameCount)
	}
	if frameCount <= 0 {
		frameCount = 2
	}
	frames := make([][]byte, frameCount)
	for i := range frames {
		frames[i] = make([]byte, format.BytesPerFrame())
	}
	return frames, nil
}

func (p *memoryTestProvider) RefreshMemoryContext(snap memory.MemorySnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshed = append(p.refreshed, snap.Clone())
}

func (p *memoryTestProvider) lastRefreshed() (memory.MemorySnapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.refreshed) == 0 {
		return memory.MemorySnapshot{}, false
	}
	return p.refreshed[len(p.refreshed)-1], true
}

func TestSessionMemory_CapabilityNegotiationAndInitialStatus(t *testing.T) {
	ctx := context.Background()
	prov := &memoryTestProvider{}
	sess := NewSession(prov, nil, SessionConfig{SessionID: "vs_mem_cap"})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetAutoTurnsAllowed(true)
	sess.SetMemorySnapshot(memory.MemorySnapshot{
		State:       memory.StateActive,
		Version:     5,
		LoadedCount: 2,
		SavedCount:  3,
	})
	sess.BeginTransportConnect()

	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityAutoTurns, CapabilityMemory, "recall"},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !ready.HasCapability(CapabilityMemory) || !ready.HasCapability(CapabilityAutoTurns) {
		t.Fatalf("expected memory and auto_turns capabilities, got %v", ready.Capabilities)
	}
	if !sess.MemoryNegotiated() {
		t.Fatal("expected MemoryNegotiated() == true")
	}

	items := sess.DrainOutboundOrdered()
	if len(items) < 2 {
		t.Fatalf("expected session.ready + memory.status, got %d items", len(items))
	}
	if items[0].Message.MessageType() != TypeSessionReady {
		t.Fatalf("first message = %s, want session.ready", items[0].Message.MessageType())
	}
	statusMsg, ok := items[1].Message.(MemoryStatusMessage)
	if !ok {
		t.Fatalf("second message = %T, want MemoryStatusMessage", items[1].Message)
	}
	if statusMsg.State != memory.StateActive || statusMsg.MemoryVersion != 5 || statusMsg.LoadedCount != 2 || statusMsg.SavedCount != 3 {
		t.Fatalf("unexpected memory.status: %#v", statusMsg)
	}
}

func TestSessionMemory_ProposeMemoryLifecycleAndMutualExclusion(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }

	var nextPlan ProviderPlan
	prov := &memoryTestProvider{
		planFn: func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
			return nextPlan, nil
		},
	}

	sess := NewSession(prov, nil, SessionConfig{SessionID: "vs_prop", Clock: clk})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetMemorySnapshot(memory.MemorySnapshot{State: memory.StateEmpty, Version: 2})
	sess.SetMemoryHooks(MemorySessionHooks{
		PrepareProposal: func(_ context.Context, call memory.ProposeMemoryCall) (MemoryProposalPrepareResult, error) {
			if call.Value == "sk-secret1234567890" {
				return MemoryProposalPrepareResult{
					Rejected:      true,
					RejectCaption: "Secrets and credentials cannot be saved to memory.",
				}, nil
			}
			return MemoryProposalPrepareResult{
				Kind:          call.Kind,
				Key:           call.Key,
				Value:         call.Value,
				DisplayText:   call.DisplayText,
				Scope:         "global",
				MemoryVersion: 2,
			}, nil
		},
	})
	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityMemory},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()

	runTurn := func(uttID string) error {
		return sess.RunCommittedTurn(ctx, &CommittedTurn{
			Epoch:       ready.Epoch,
			TurnID:      1,
			UtteranceID: uttID,
			RequestID:   "req_" + uttID,
			AudioFormat: DefaultAudioFormat(),
			AdmittedAt:  now,
		}, nil)
	}

	// 1. Mutual exclusion: ToolCall + ProposeMemoryCall -> ErrInvalidProviderResponse.
	nextPlan = ProviderPlan{
		ToolCall:          &ProviderToolCall{ProviderToolCallID: "tc1", RequestID: "r1", TargetHint: "Atlas", Body: "hi"},
		ProposeMemoryCall: &memory.ProposeMemoryCall{Kind: "alias", Key: "release team", Value: "Atlas", DisplayText: "Atlas"},
	}
	err = runTurn("utt_both")
	if !errors.Is(err, ErrInvalidProviderResponse) {
		t.Fatalf("expected ErrInvalidProviderResponse for mutually exclusive plan, got %v", err)
	}
	sess.DrainOutboundOrdered()

	// 2. Rejected secret proposal emits caption and zero proposals.
	nextPlan = ProviderPlan{
		ProposeMemoryCall: &memory.ProposeMemoryCall{Kind: "fact", Key: "api", Value: "sk-secret1234567890", DisplayText: "secret"},
	}
	if err := runTurn("utt_secret"); err != nil {
		t.Fatalf("runTurn secret: %v", err)
	}
	items := sess.DrainOutboundOrdered()
	for _, it := range items {
		if it.Message != nil && it.Message.MessageType() == TypeMemoryProposal {
			t.Fatal("rejected secret must not emit memory.proposal")
		}
	}

	// 3. Valid proposal emits memory.proposal; BeginProposalSave -> Valid; ReleaseSave -> pending; Cancel -> Invalidated.
	nextPlan = ProviderPlan{
		ProposeMemoryCall: &memory.ProposeMemoryCall{Kind: "alias", Key: "release team", Value: "Atlas", DisplayText: "By release team I mean Atlas"},
	}
	if err := runTurn("utt_valid1"); err != nil {
		t.Fatalf("runTurn valid1: %v", err)
	}
	items = sess.DrainOutboundOrdered()
	var prop1 MemoryProposalMessage
	found := false
	for _, it := range items {
		if pm, ok := it.Message.(MemoryProposalMessage); ok {
			prop1 = pm
			found = true
		}
	}
	if !found {
		t.Fatalf("expected memory.proposal in outbound messages, got %#v", items)
	}
	v2 := int64(2)
	if got := sess.BeginProposalSave(prop1.ProposalID, &v2, 2, false); got != ProposalCheckValid {
		t.Fatalf("BeginProposalSave = %v, want ProposalCheckValid", got)
	}
	// Second concurrent BeginProposalSave while saving -> ProposalCheckInvalidated.
	if got := sess.BeginProposalSave(prop1.ProposalID, &v2, 2, false); got != ProposalCheckInvalidated {
		t.Fatalf("concurrent BeginProposalSave while saving = %v, want ProposalCheckInvalidated", got)
	}
	// ReleaseProposalSave reverts saving -> pending.
	sess.ReleaseProposalSave(prop1.ProposalID)

	// Cancel via card.action -> BeginProposalSave becomes ProposalCheckInvalidated.
	if err := sess.HandleCardAction(ctx, CardActionMessage{
		V:          ProtocolVersion,
		Type:       TypeCardAction,
		Epoch:      ready.Epoch,
		ProposalID: prop1.ProposalID,
		Action:     CardActionCancelMemory,
	}); err != nil {
		t.Fatalf("HandleCardAction cancel_memory: %v", err)
	}
	if got := sess.BeginProposalSave(prop1.ProposalID, &v2, 2, false); got != ProposalCheckInvalidated {
		t.Fatalf("BeginProposalSave after cancel = %v, want ProposalCheckInvalidated", got)
	}

	// 4. Second proposal reserved via BeginProposalSave and saved via MarkProposalSaved cannot be reused.
	if err := runTurn("utt_valid2"); err != nil {
		t.Fatalf("runTurn valid2: %v", err)
	}
	items = sess.DrainOutboundOrdered()
	var prop2 MemoryProposalMessage
	for _, it := range items {
		if pm, ok := it.Message.(MemoryProposalMessage); ok {
			prop2 = pm
		}
	}
	if prop2.ProposalID == "" {
		t.Fatal("expected second memory.proposal")
	}
	if got := sess.BeginProposalSave(prop2.ProposalID, &v2, 2, false); got != ProposalCheckValid {
		t.Fatalf("BeginProposalSave prop2 = %v, want ProposalCheckValid", got)
	}
	if !sess.MarkProposalSaved(prop2.ProposalID) {
		t.Fatal("expected MarkProposalSaved to return true")
	}
	if got := sess.BeginProposalSave(prop2.ProposalID, &v2, 2, false); got != ProposalCheckInvalidated {
		t.Fatalf("BeginProposalSave after MarkProposalSaved = %v, want ProposalCheckInvalidated", got)
	}

	// 5. Third proposal expires after ProposalTTL.
	if err := runTurn("utt_valid3"); err != nil {
		t.Fatalf("runTurn valid3: %v", err)
	}
	items = sess.DrainOutboundOrdered()
	var prop3 MemoryProposalMessage
	for _, it := range items {
		if pm, ok := it.Message.(MemoryProposalMessage); ok {
			prop3 = pm
		}
	}
	now = now.Add(ProposalTTL + time.Second)
	if got := sess.BeginProposalSave(prop3.ProposalID, &v2, 2, false); got != ProposalCheckInvalidated {
		t.Fatalf("BeginProposalSave after TTL = %v, want ProposalCheckInvalidated", got)
	}
}

// TestSessionMemory_RetryMemoryVsPauseRace verifies Mandatory Extra Test Case #2:
// if Pause (higher memory_version) wins while retry_memory is already in flight,
// the late retry_memory result is discarded and the session stays in paused
// state with 0 entries loaded.
func TestSessionMemory_RetryMemoryVsPauseRace(t *testing.T) {
	ctx := context.Background()
	prov := &memoryTestProvider{}
	sess := NewSession(prov, nil, SessionConfig{SessionID: "vs_race"})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetMemorySnapshot(memory.MemorySnapshot{
		State:   memory.StateDegradedSlow,
		Version: 0,
	})

	retryEntered := make(chan struct{})
	releaseRetry := make(chan struct{})
	sess.SetMemoryHooks(MemorySessionHooks{
		RetryHydrate: func(_ context.Context) (memory.MemorySnapshot, error) {
			close(retryEntered)
			<-releaseRetry
			// Stale snapshot from version 0 (read before Pause bumped version to 1).
			return memory.MemorySnapshot{
				State:       memory.StateActive,
				Version:     0,
				LoadedCount: 2,
				SavedCount:  2,
				Entries: []memory.HydratedEntry{
					{ID: "e1", Kind: "alias", Scope: "global", NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Atlas"},
					{ID: "e2", Kind: "preference", Scope: "global", NormalizedKey: "style", NormalizedValue: "concise", DisplayText: "concise"},
				},
			}, nil
		},
	})

	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityMemory},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()

	// Start retry_memory in flight.
	retryDone := make(chan error, 1)
	go func() {
		retryDone <- sess.HandleCardAction(ctx, CardActionMessage{
			V:      ProtocolVersion,
			Type:   TypeCardAction,
			Epoch:  ready.Epoch,
			Action: CardActionRetryMemory,
		})
	}()

	<-retryEntered

	// Pause wins with higher memory_version (1) while retry_memory is in flight.
	pausedSnap := memory.MemorySnapshot{
		State:       memory.StatePaused,
		Version:     1,
		LoadedCount: 0,
		SavedCount:  2,
	}
	if applied := sess.InvalidateMemory(1, MemoryInvalidatedPaused, nil, pausedSnap); !applied {
		t.Fatal("expected Pause invalidation to apply")
	}

	// Release the stale in-flight retry_memory.
	close(releaseRetry)
	if err := <-retryDone; err != nil {
		t.Fatalf("retry_memory returned error: %v", err)
	}

	snap := sess.MemorySnapshot()
	if snap.State != memory.StatePaused {
		t.Fatalf("session memory state = %q, want paused", snap.State)
	}
	if snap.Version != 1 {
		t.Fatalf("session memory version = %d, want 1", snap.Version)
	}
	if snap.LoadedCount != 0 || len(snap.Entries) != 0 {
		t.Fatalf("expected 0 loaded entries while paused, got loaded=%d entries=%d", snap.LoadedCount, len(snap.Entries))
	}
	if last, ok := prov.lastRefreshed(); !ok || last.State != memory.StatePaused || len(last.Entries) != 0 {
		t.Fatalf("expected provider last refreshed state to remain paused with 0 entries, got %#v", last)
	}
}

func TestSessionMemory_MidFlightInvalidationDiscardsStaleAnswer(t *testing.T) {
	ctx := context.Background()
	planEntered := make(chan struct{})
	releasePlan := make(chan struct{})

	prov := &memoryTestProvider{
		planFn: func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
			close(planEntered)
			<-releasePlan
			return ProviderPlan{DirectReply: "Stale answer using forgotten alias Atlas."}, nil
		},
	}

	sess := NewSession(prov, nil, SessionConfig{SessionID: "vs_midflight"})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetMemorySnapshot(memory.MemorySnapshot{
		State:       memory.StateActive,
		Version:     3,
		LoadedCount: 1,
		SavedCount:  1,
		Entries: []memory.HydratedEntry{
			{ID: "e-alias", Kind: "alias", Scope: "global", NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Atlas"},
		},
	})
	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityMemory},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()

	turnDone := make(chan error, 1)
	go func() {
		turnDone <- sess.RunCommittedTurn(ctx, &CommittedTurn{
			Epoch:       ready.Epoch,
			TurnID:      1,
			UtteranceID: "utt_stale",
			RequestID:   "req_stale",
			AudioFormat: DefaultAudioFormat(),
			AdmittedAt:  time.Now(),
		}, nil)
	}()

	<-planEntered

	// Mid-flight forget arrives (version 3 -> 4).
	sess.InvalidateMemory(4, MemoryInvalidatedForgotten, []string{"e-alias"}, memory.MemorySnapshot{
		State:       memory.StateEmpty,
		Version:     4,
		LoadedCount: 0,
		SavedCount:  0,
	})

	// Release stale provider response.
	close(releasePlan)
	if err := <-turnDone; err != nil {
		t.Fatalf("RunCommittedTurn: %v", err)
	}

	items := sess.DrainOutboundOrdered()
	var sawInvalidated, sawRecoveryCaption bool
	for _, it := range items {
		if it.Frame != nil {
			t.Fatal("stale answer must emit zero audio frames")
		}
		switch m := it.Message.(type) {
		case MemoryInvalidatedMessage:
			sawInvalidated = true
			if m.Reason != MemoryInvalidatedForgotten || m.MemoryVersion != 4 {
				t.Fatalf("unexpected memory.invalidated: %#v", m)
			}
		case CaptionUpdateMessage:
			if m.Text == "Stale answer using forgotten alias Atlas." {
				t.Fatal("stale answer caption leaked to client")
			}
			if m.Text == memoryChangedPrompt {
				sawRecoveryCaption = true
			}
		}
	}
	if !sawInvalidated {
		t.Fatal("expected memory.invalidated message")
	}
	if !sawRecoveryCaption {
		t.Fatal("expected neutral recovery caption")
	}
	if last, ok := prov.lastRefreshed(); !ok || last.Version != 4 || len(last.Entries) != 0 {
		t.Fatalf("expected provider refreshed with version 4 empty snapshot, got %#v", last)
	}
}

func TestSessionMemory_MidSynthInvalidationDropsStaleCaption(t *testing.T) {
	ctx := context.Background()
	synthEntered := make(chan struct{})
	releaseSynth := make(chan struct{})
	const staleText = "Stale forgotten memory answer that must never leak as a caption."

	prov := &memoryTestProvider{
		planFn: func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
			return ProviderPlan{DirectReply: staleText}, nil
		},
		synthFn: func(_ context.Context, _ string, _ string, format AudioFormat, frameCount int) ([][]byte, error) {
			close(synthEntered)
			<-releaseSynth
			frames := make([][]byte, frameCount)
			for i := range frames {
				frames[i] = make([]byte, format.BytesPerFrame())
			}
			return frames, nil
		},
	}

	sess := NewSession(prov, nil, SessionConfig{SessionID: "vs_midsynth"})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetMemorySnapshot(memory.MemorySnapshot{
		State:       memory.StateActive,
		Version:     3,
		LoadedCount: 1,
		SavedCount:  1,
		Entries: []memory.HydratedEntry{
			{ID: "e-alias", Kind: "alias", Scope: "global", NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Atlas"},
		},
	})
	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityMemory},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutboundOrdered()

	turnDone := make(chan error, 1)
	go func() {
		turnDone <- sess.RunCommittedTurn(ctx, &CommittedTurn{
			Epoch:       ready.Epoch,
			TurnID:      1,
			UtteranceID: "utt_midsynth",
			RequestID:   "req_midsynth",
			AudioFormat: DefaultAudioFormat(),
			AdmittedAt:  time.Now(),
		}, nil)
	}()

	// Wait until SynthesizeSpeech is running with s.mu released.
	<-synthEntered

	// InvalidateMemory fires mid-SynthesizeSpeech: cancels turn + bumps outputFence,
	// causing synthesizeVerifiedLocked to return errPlaybackSuperseded.
	sess.InvalidateMemory(4, MemoryInvalidatedForgotten, []string{"e-alias"}, memory.MemorySnapshot{
		State:   memory.StateEmpty,
		Version: 4,
	})
	close(releaseSynth)
	if err := <-turnDone; err != nil {
		t.Fatalf("RunCommittedTurn: %v", err)
	}

	items := sess.DrainOutboundOrdered()
	sawInvalidated := false
	for _, it := range items {
		if it.Frame != nil {
			t.Fatal("stale mid-synth turn must emit zero audio frames")
		}
		switch m := it.Message.(type) {
		case MemoryInvalidatedMessage:
			sawInvalidated = true
		case CaptionUpdateMessage:
			if m.Text == staleText {
				t.Fatalf("stale answer leaked as caption.update after memory.invalidated: %q", m.Text)
			}
		}
	}
	if !sawInvalidated {
		t.Fatal("expected memory.invalidated message")
	}
}
