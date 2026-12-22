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
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// capturingDispatcher records the DispatchRequest (including the real
// Session-minted DispatchAuthorization) emitted by a voiceproto.Session without
// requiring any test-only minting backdoor in production code.
type capturingDispatcher struct {
	mu      sync.Mutex
	lastReq voiceproto.DispatchRequest
	calls   int
}

func (d *capturingDispatcher) ResolveTarget(_ context.Context, _ voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied}, nil
}

func (d *capturingDispatcher) Dispatch(_ context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.lastReq = req
	d.calls++
	d.mu.Unlock()
	return voiceproto.DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: "msg-captured",
		Recipient: req.TargetHint,
		Project:   req.ProjectHint,
	}, nil
}

func (d *capturingDispatcher) Reconcile(_ context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown}, nil
}

type fixedToolProvider struct {
	call voiceproto.ProviderToolCall
}

func (p *fixedToolProvider) PlanUtterance(_ context.Context, _ voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	cp := p.call
	return voiceproto.ProviderPlan{ToolCall: &cp}, nil
}

func (p *fixedToolProvider) RespondToReceipt(_ context.Context, _ string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "Sent to " + receipt.Recipient, FrameCount: 1}, nil
}

func (p *fixedToolProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount < 1 {
		frameCount = 1
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

// mintSessionAuthToken obtains a genuine session-bound DispatchAuthorization
// by executing one turn on a real voiceproto.Session.
func mintSessionAuthToken(t *testing.T, sessionID, reqID string) *voiceproto.DispatchAuthorization {
	t.Helper()
	ctx := context.Background()
	capDisp := &capturingDispatcher{}
	prov := &fixedToolProvider{
		call: voiceproto.ProviderToolCall{
			ProviderToolCallID: "call-" + reqID,
			RequestID:          reqID,
			TargetHint:         "agent-alpha",
			ProjectHint:        "proj-alpha",
			Body:               "status check",
		},
	}
	sess := voiceproto.NewSession(prov, capDisp, voiceproto.SessionConfig{SessionID: sessionID})
	defer sess.Close()
	if _, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		SessionID:  sessionID,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleInputStart(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       1,
		UtteranceID: "utt-" + reqID,
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}, reqID, "check agent alpha"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       1,
		UtteranceID: "utt-" + reqID,
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndStop,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	capDisp.mu.Lock()
	auth := capDisp.lastReq.Authorization
	capDisp.mu.Unlock()
	if !auth.Valid() {
		t.Fatalf("expected valid minted DispatchAuthorization, got %+v", auth)
	}
	return auth
}

func TestDelegateDispatcher_RefusesMissingZeroForeignReusedAndMismatchedTokens(t *testing.T) {
	ctx := context.Background()
	hub := newIntegratedHubDeps(t)
	aliceID := uuid.NewString()
	_, proj, ag := seedIntEntity(t, hub.st, aliceID, "proj-alpha", "agent-alpha")
	hub.setAllowed(aliceID, ag.ID, true)
	snap := AuthSnapshot{UserID: aliceID, Identity: newIntUser(aliceID)}

	disp := newDelegateDispatcher(hub, func() AuthSnapshot { return snap }, "sess-A")

	// 1. Missing (nil) authorization -> refused before DispatchDelegate.
	rec, err := disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:   "req-missing",
		TargetHint:  ag.Slug,
		ProjectHint: proj.Slug,
		Body:        "hello",
	})
	if err != nil {
		t.Fatalf("Dispatch nil auth err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied {
		t.Fatalf("nil auth outcome = %q, want denied", rec.Outcome)
	}
	if len(hub.dispatchSnaps) != 0 || len(hub.dispatched) != 0 {
		t.Fatalf("nil auth must not reach DispatchDelegate: snaps=%d dispatched=%d", len(hub.dispatchSnaps), len(hub.dispatched))
	}

	// 2. Zero-value (externally constructed) authorization -> refused.
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-zero",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "hello",
		Authorization: &voiceproto.DispatchAuthorization{},
	})
	if err != nil {
		t.Fatalf("Dispatch zero auth err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatchSnaps) != 0 {
		t.Fatalf("zero auth must be refused: rec=%+v snaps=%d", rec, len(hub.dispatchSnaps))
	}

	// 3. Foreign session token (minted by sess-B, presented to sess-A) -> refused.
	foreignAuth := mintSessionAuthToken(t, "sess-B", "req-foreign")
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-foreign",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "hello",
		Authorization: foreignAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch foreign auth err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatchSnaps) != 0 || len(hub.dispatched) != 0 {
		t.Fatalf("foreign session token must be refused: rec=%+v snaps=%d dispatched=%d", rec, len(hub.dispatchSnaps), len(hub.dispatched))
	}

	// 4. Mismatched RequestID -> refused.
	validAuth := mintSessionAuthToken(t, "sess-A", "req-good-1")
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-other",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "hello",
		Authorization: validAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch mismatched req err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatchSnaps) != 0 {
		t.Fatalf("mismatched RequestID must be refused: rec=%+v snaps=%d", rec, len(hub.dispatchSnaps))
	}

	// 5. Mismatched PinnedAgentID -> refused (and token not consumed on validation failure).
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-good-1",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		PinnedAgentID: ag.ID,
		Body:          "hello",
		Authorization: validAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch mismatched agent err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatchSnaps) != 0 {
		t.Fatalf("mismatched PinnedAgentID must be refused: rec=%+v snaps=%d", rec, len(hub.dispatchSnaps))
	}

	// 6. Valid token first use -> accepted (1 dispatch).
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-good-1",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "hello",
		Authorization: validAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch valid auth err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeAccepted || len(hub.dispatchSnaps) != 1 || len(hub.dispatched) != 1 {
		t.Fatalf("valid auth must succeed once: rec=%+v snaps=%d dispatched=%d", rec, len(hub.dispatchSnaps), len(hub.dispatched))
	}

	// 7. Reused token (same DispatchAuthorization presented again) -> refused, zero additional calls.
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-good-1",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "hello again",
		Authorization: validAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch reused auth err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatchSnaps) != 1 || len(hub.dispatched) != 1 {
		t.Fatalf("reused token must be refused: rec=%+v snaps=%d dispatched=%d", rec, len(hub.dispatchSnaps), len(hub.dispatched))
	}
}

func TestDelegateDispatcher_ConcurrentTokenReuseAllowsAtMostOne(t *testing.T) {
	ctx := context.Background()
	hub := newIntegratedHubDeps(t)
	aliceID := uuid.NewString()
	_, proj, ag := seedIntEntity(t, hub.st, aliceID, "proj-race", "agent-race")
	hub.setAllowed(aliceID, ag.ID, true)
	snap := AuthSnapshot{UserID: aliceID, Identity: newIntUser(aliceID)}

	disp := newDelegateDispatcher(hub, func() AuthSnapshot { return snap }, "sess-race")
	auth := mintSessionAuthToken(t, "sess-race", "req-race-1")

	const goroutines = 16
	var accepted atomic.Int32
	var denied atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec, err := disp.Dispatch(ctx, voiceproto.DispatchRequest{
				RequestID:     "req-race-1",
				TargetHint:    ag.Slug,
				ProjectHint:   proj.Slug,
				Body:          "concurrent ping",
				Authorization: auth,
			})
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			switch rec.Outcome {
			case voiceproto.ToolOutcomeAccepted:
				accepted.Add(1)
			case voiceproto.ToolOutcomeDenied:
				denied.Add(1)
			default:
				t.Errorf("unexpected outcome: %q", rec.Outcome)
			}
		}()
	}
	close(start)
	wg.Wait()

	if accepted.Load() != 1 || denied.Load() != goroutines-1 {
		t.Fatalf("concurrent reuse: accepted=%d denied=%d, want 1 and %d", accepted.Load(), denied.Load(), goroutines-1)
	}
	if len(hub.dispatchSnaps) != 1 || len(hub.dispatched) != 1 {
		t.Fatalf("expected exactly 1 backend dispatch: snaps=%d dispatched=%d", len(hub.dispatchSnaps), len(hub.dispatched))
	}
}

func TestDelegateDispatcher_RevokedAccessAndSubstringRefused(t *testing.T) {
	ctx := context.Background()
	hub := newIntegratedHubDeps(t)
	aliceID := uuid.NewString()
	_, proj, ag := seedIntEntity(t, hub.st, aliceID, "proj-atlas", "build-runner")
	hub.setAllowed(aliceID, ag.ID, true)
	snap := AuthSnapshot{UserID: aliceID, Identity: newIntUser(aliceID)}

	disp := newDelegateDispatcher(hub, func() AuthSnapshot { return snap }, "sess-rev")

	// ResolveTarget read-only check: exact match resolves with fingerprint.
	res, err := disp.ResolveTarget(ctx, voiceproto.ResolveTargetRequest{
		TargetHint:  "build runner",
		ProjectHint: proj.Slug,
	})
	if err != nil {
		t.Fatalf("ResolveTarget exact err: %v", err)
	}
	if res.Outcome != voiceproto.ResolveOutcomeResolved || res.Target == nil || res.Target.AgentID != ag.ID || res.Target.Fingerprint == "" {
		t.Fatalf("expected resolved target with fingerprint: %+v", res)
	}
	fp := res.Target.Fingerprint

	// Substring-only ResolveTarget returns candidate only, never Target.
	subRes, err := disp.ResolveTarget(ctx, voiceproto.ResolveTargetRequest{
		TargetHint:  "uild",
		ProjectHint: proj.Slug,
	})
	if err != nil {
		t.Fatalf("ResolveTarget substring err: %v", err)
	}
	if subRes.Outcome != voiceproto.ResolveOutcomeSubstringOnly || subRes.Target != nil || len(subRes.Candidates) != 1 {
		t.Fatalf("expected substring_only with nil Target: %+v", subRes)
	}

	// Substring-only Dispatch even with valid token must fail closed (zero sends).
	subAuth := mintSessionAuthToken(t, "sess-rev", "req-sub-1")
	rec, err := disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-sub-1",
		TargetHint:    "uild",
		ProjectHint:   proj.Slug,
		Body:          "hello",
		Authorization: subAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch substring err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatched) != 0 {
		t.Fatalf("substring-only dispatch must be denied: rec=%+v dispatched=%d", rec, len(hub.dispatched))
	}

	// Revoke agent access after resolution: ResolveTarget (pinned and hint) and Dispatch both deny.
	hub.setAllowed(aliceID, ag.ID, false)

	pinnedRes, err := disp.ResolveTarget(ctx, voiceproto.ResolveTargetRequest{
		PinnedAgentID:     ag.ID,
		PinnedFingerprint: fp,
	})
	if err != nil {
		t.Fatalf("ResolveTarget revoked pinned err: %v", err)
	}
	if pinnedRes.Outcome != voiceproto.ResolveOutcomeDenied || pinnedRes.Target != nil {
		t.Fatalf("revoked pinned target must be denied: %+v", pinnedRes)
	}

	revAuth := mintSessionAuthToken(t, "sess-rev", "req-rev-1")
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-rev-1",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "should not send",
		Authorization: revAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch revoked agent err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatched) != 0 {
		t.Fatalf("revoked agent dispatch must be denied with zero sends: rec=%+v dispatched=%d", rec, len(hub.dispatched))
	}

	// Re-allow agent, then revoke session standing: Dispatch denies with zero sends.
	hub.setAllowed(aliceID, ag.ID, true)
	hub.mu.Lock()
	hub.standing[aliceID] = StandingRevoked
	hub.mu.Unlock()

	standAuth := mintSessionAuthToken(t, "sess-rev", "req-stand-1")
	rec, err = disp.Dispatch(ctx, voiceproto.DispatchRequest{
		RequestID:     "req-stand-1",
		TargetHint:    ag.Slug,
		ProjectHint:   proj.Slug,
		Body:          "should not send",
		Authorization: standAuth,
	})
	if err != nil {
		t.Fatalf("Dispatch revoked standing err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatched) != 0 {
		t.Fatalf("revoked standing dispatch must be denied with zero sends: rec=%+v dispatched=%d", rec, len(hub.dispatched))
	}
}

func TestDispatchDelegate_DefenseInDepthRefusesUnauthenticatedCall(t *testing.T) {
	ctx := context.Background()
	hub := newIntegratedHubDeps(t)
	aliceID := uuid.NewString()
	_, proj, ag := seedIntEntity(t, hub.st, aliceID, "proj-did", "agent-did")
	hub.setAllowed(aliceID, ag.ID, true)
	snap := AuthSnapshot{UserID: aliceID, Identity: newIntUser(aliceID)}

	// Calling DispatchDelegate directly (bypassing delegateDispatcher) without
	// Authorization must still be refused.
	rec, err := hub.DispatchDelegate(ctx, snap, voiceproto.DispatchRequest{
		RequestID:   "req-direct-no-auth",
		TargetHint:  ag.Slug,
		ProjectHint: proj.Slug,
		Body:        "bypass attempt",
	})
	if err != nil {
		t.Fatalf("DispatchDelegate direct err: %v", err)
	}
	if rec.Outcome != voiceproto.ToolOutcomeDenied || len(hub.dispatched) != 0 {
		t.Fatalf("defense-in-depth must refuse unauthenticated DispatchDelegate: rec=%+v dispatched=%d", rec, len(hub.dispatched))
	}
}
