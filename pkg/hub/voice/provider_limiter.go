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
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

var (
	errProviderTurnRateLimited = voiceproto.ErrTurnBudgetExhausted

	_ voiceproto.Provider                    = (*rateLimitedProvider)(nil)
	_ voiceproto.LocalSpeechDiscarder        = (*rateLimitedProvider)(nil)
	_ voiceproto.TranscriptSynthesizer       = (*rateLimitedProvider)(nil)
	_ voiceproto.CatchupRecapSynthesizer     = (*rateLimitedProvider)(nil)
	_ voiceproto.RecallProvider              = (*rateLimitedProvider)(nil)
	_ voiceproto.VerifiedSpeechInputReporter = (*rateLimitedProvider)(nil)
	_ memory.MemoryRefreshProvider           = (*rateLimitedProvider)(nil)
	_ memory.MemoryLifecycleProvider         = (*rateLimitedProvider)(nil)
)

// localSpeechTaker is an optional internal interface implemented by provider
// adapters that can atomically consume local-only speech outcomes (cues,
// cached receipt audio, local missing-audio failures, and stale/evicted
// receipt guards) without making an upstream network call.
type localSpeechTaker interface {
	TryTakeLocalSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, bool, error)
}

// localSpeechTranscriptTaker is localSpeechTaker that also returns the
// provider's output transcript stored with cached audio, so transcript checks
// on cached audio see the provider's own transcript.
type localSpeechTranscriptTaker interface {
	TryTakeLocalSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, string, bool, error)
}

// rateLimitedProvider wraps a per-session voiceproto.Provider with per-user
// turn rate limiting and a Hub-wide concurrent provider-turn semaphore.
type rateLimitedProvider struct {
	inner    voiceproto.Provider
	registry *SessionRegistry
	userID   string
}

func (p *rateLimitedProvider) acquireTurn(ctx context.Context) (func(), error) {
	if !p.registry.AllowProviderTurn(p.userID) {
		return nil, errProviderTurnRateLimited
	}
	select {
	case p.registry.providerTurnSem <- struct{}{}:
		return func() { <-p.registry.providerTurnSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *rateLimitedProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	release, err := p.acquireTurn(ctx)
	if err != nil {
		return voiceproto.ProviderPlan{}, err
	}
	defer release()
	return p.inner.PlanUtterance(ctx, req)
}

func (p *rateLimitedProvider) RefreshMemoryContext(snap memory.MemorySnapshot) {
	if rp, ok := p.inner.(memory.MemoryRefreshProvider); ok && rp != nil {
		rp.RefreshMemoryContext(snap)
	}
}

func (p *rateLimitedProvider) SetMemoryEnabled(enabled bool) {
	if lp, ok := p.inner.(memory.MemoryLifecycleProvider); ok && lp != nil {
		lp.SetMemoryEnabled(enabled)
	}
}

func (p *rateLimitedProvider) ClearMemoryContext() {
	if lp, ok := p.inner.(memory.MemoryLifecycleProvider); ok && lp != nil {
		lp.ClearMemoryContext()
	}
}

func (p *rateLimitedProvider) RespondToReceipt(ctx context.Context, providerToolCallID string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	release, err := p.acquireTurn(ctx)
	if err != nil {
		return voiceproto.SpokenResponse{}, err
	}
	defer release()
	return p.inner.RespondToReceipt(ctx, providerToolCallID, receipt)
}

// RespondToRead forwards the read-only recall round trip to the wrapped
// provider under the same per-user turn limits as any other provider call.
func (p *rateLimitedProvider) RespondToRead(ctx context.Context, providerToolCallID string, facts recall.Facts) (voiceproto.SpokenResponse, error) {
	rp, ok := p.inner.(voiceproto.RecallProvider)
	if !ok {
		return voiceproto.SpokenResponse{}, errors.New("voice provider does not support recall")
	}
	release, err := p.acquireTurn(ctx)
	if err != nil {
		return voiceproto.SpokenResponse{}, err
	}
	defer release()
	return rp.RespondToRead(ctx, providerToolCallID, facts)
}

func (p *rateLimitedProvider) SynthesizeSpeech(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	frames, _, err := p.synthesizeSpeech(ctx, refID, text, format, frameCount, false)
	return frames, err
}

// SynthesizeSpeechWithTranscript implements voiceproto.TranscriptSynthesizer,
// forwarding to an inner TranscriptSynthesizer when available and falling back
// to SynthesizeSpeech (empty transcript) otherwise, while keeping local cues
// and local cache hits off the remote turn budget.
func (p *rateLimitedProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	return p.synthesizeSpeech(ctx, refID, text, format, frameCount, true)
}

// SynthesizeCatchupRecap implements voiceproto.CatchupRecapSynthesizer,
// consuming one provider turn under the per-user turn limiter and Hub-wide
// concurrency semaphore for the entire grouped recap rather than N turns.
func (p *rateLimitedProvider) SynthesizeCatchupRecap(ctx context.Context, req voiceproto.CatchupRecapRequest, format voiceproto.AudioFormat) ([][]byte, string, error) {
	synth, ok := p.inner.(voiceproto.CatchupRecapSynthesizer)
	if !ok {
		return nil, "", voiceproto.ErrSpeechUnavailable
	}
	release, err := p.acquireTurn(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()
	return synth.SynthesizeCatchupRecap(ctx, req, format)
}

func (p *rateLimitedProvider) synthesizeSpeech(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int, withTranscript bool) ([][]byte, string, error) {
	// Local non-verbal cues do not incur upstream provider calls.
	if voiceproto.SynthesisPurposeFromContext(ctx) == voiceproto.SynthesisPurposeCue || voiceproto.IsCueRequest(refID, text) {
		frames, err := p.inner.SynthesizeSpeech(ctx, refID, text, format, frameCount)
		return frames, "", err
	}
	// Cached local speech or local-only outcomes do not consume remote turn budget.
	if lt, ok := p.inner.(localSpeechTranscriptTaker); ok && withTranscript {
		if frames, transcript, handled, err := lt.TryTakeLocalSpeechWithTranscript(ctx, refID, text, format); handled {
			return frames, transcript, err
		}
	} else if lt, ok := p.inner.(localSpeechTaker); ok {
		if frames, handled, err := lt.TryTakeLocalSpeech(ctx, refID, text, format); handled {
			return frames, "", err
		}
	}
	// Exact recall is served only from cached provider audio: a miss never
	// becomes a fresh provider turn or a budget charge.
	if voiceproto.SynthesisPurposeFromContext(ctx) == voiceproto.SynthesisPurposeExactRecall {
		return nil, "", voiceproto.ErrSpeechUnavailable
	}
	release, err := p.acquireTurn(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()
	if withTranscript {
		if ts, ok := p.inner.(voiceproto.TranscriptSynthesizer); ok {
			return ts.SynthesizeSpeechWithTranscript(ctx, refID, text, format, frameCount)
		}
	}
	frames, err := p.inner.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, "", err
}

// DiscardLocalSpeech forwards Session's skipped-receipt invalidation to the
// underlying provider adapter so unused cached receipt audio is zeroed and
// marked consumed through the rate-limiter wrapper.
func (p *rateLimitedProvider) DiscardLocalSpeech(refID string) {
	if d, ok := p.inner.(voiceproto.LocalSpeechDiscarder); ok {
		d.DiscardLocalSpeech(refID)
	}
}

// HasVerifiedSpeechInput forwards voiceproto.VerifiedSpeechInputReporter to
// the underlying provider adapter when it reports verified speech capability.
func (p *rateLimitedProvider) HasVerifiedSpeechInput() bool {
	if r, ok := p.inner.(voiceproto.VerifiedSpeechInputReporter); ok {
		return r.HasVerifiedSpeechInput()
	}
	return true
}

// maxConsumedAuthNonces caps the per-session consumed-nonce set. Once reached,
// further dispatches fail closed rather than evicting prior nonces, ensuring a
// previously consumed token can never become valid again within a session.
const maxConsumedAuthNonces = 4096

// delegateDispatcher bridges voiceproto.Dispatcher to the Hub's live-authorized
// personal delegate service via hubvoice.Deps, reading the session's current
// AuthSnapshot dynamically on every ResolveTarget, Dispatch, and Reconcile call
// so same-user reconnects immediately reflect refreshed credentials and session
// caveats.
//
// Trust boundary: Dispatch refuses any request lacking a valid, unconsumed,
// session-bound voiceproto.DispatchAuthorization matching the bound sessionID,
// req.RequestID, and req.PinnedAgentID before invoking Deps.DispatchDelegate.
type delegateDispatcher struct {
	deps             Deps
	snapshot         func() AuthSnapshot
	sessionID        string
	continuity       *continuityHooks
	memDeps          MemoryDeps
	memoryNegotiated func() bool
	clock            func() time.Time

	mu            sync.Mutex
	consumedNonce map[[16]byte]struct{}
}

func newDelegateDispatcher(deps Deps, snapshot func() AuthSnapshot, sessionID string) *delegateDispatcher {
	return &delegateDispatcher{
		deps:          deps,
		snapshot:      snapshot,
		sessionID:     sessionID,
		consumedNonce: make(map[[16]byte]struct{}),
	}
}

func (d *delegateDispatcher) withContinuity(hooks *continuityHooks) *delegateDispatcher {
	d.continuity = hooks
	return d
}

func (d *delegateDispatcher) withMemory(memDeps MemoryDeps, memoryNegotiated func() bool, clock func() time.Time) *delegateDispatcher {
	d.memDeps = memDeps
	d.memoryNegotiated = memoryNegotiated
	d.clock = clock
	return d
}

// EnsureCommittedIntent implements voiceproto.IntentCommitter so non-speech
// origins entering Session.guardedSend persist a pre-dispatch intent before
// ConsumeDraft/Dispatch.
func (d *delegateDispatcher) EnsureCommittedIntent(ctx context.Context, requestID, utteranceID string) error {
	if d.continuity == nil {
		return nil
	}
	return d.continuity.ensureCommittedIntent(ctx, d.snapshot().UserID, requestID, utteranceID)
}

// SettleAbortedIntent implements voiceproto.IntentCommitter to clean up a
// committed intent if Session.guardedSend aborts before Dispatcher.Dispatch.
func (d *delegateDispatcher) SettleAbortedIntent(ctx context.Context, requestID, reason string) {
	if d.continuity == nil {
		return
	}
	d.continuity.settleAbortedIntent(ctx, d.snapshot().UserID, requestID, reason)
}

func (d *delegateDispatcher) memoryAliasActive() bool {
	if d.memDeps == nil || !d.memDeps.MemoryExperimentEnabled() {
		return false
	}
	if d.memoryNegotiated != nil && !d.memoryNegotiated() {
		return false
	}
	return true
}

func (d *delegateDispatcher) now() time.Time {
	if d.clock != nil {
		return d.clock().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (d *delegateDispatcher) ResolveTarget(ctx context.Context, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	snap := d.snapshot()
	res, err := d.deps.ResolveDelegateTarget(ctx, snap, req)
	if err != nil || req.PinnedAgentID != "" || res.Outcome != voiceproto.ResolveOutcomeDenied || strings.TrimSpace(req.TargetHint) == "" {
		return res, err
	}
	if !d.memoryAliasActive() {
		return res, nil
	}
	alias, _ := ResolveMemoryAlias(ctx, d.memDeps, snap, req.TargetHint, req.ProjectHint, "", d.now())
	if alias == nil {
		return res, nil
	}
	return d.deps.ResolveDelegateTarget(ctx, snap, voiceproto.ResolveTargetRequest{
		TargetHint:  alias.Entry.NormalizedValue,
		ProjectHint: req.ProjectHint,
	})
}

func (d *delegateDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	if !d.consumeAuthorization(req) {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "dispatch authorization required",
		}, nil
	}
	snap := d.snapshot()
	if req.PinnedAgentID == "" && strings.TrimSpace(req.TargetHint) != "" && d.memoryAliasActive() {
		// Exact/live directory match ALWAYS beats alias; only consult an
		// authorized alias when raw TargetHint matched nothing in live directory.
		if liveRes, liveErr := d.deps.ResolveDelegateTarget(ctx, snap, voiceproto.ResolveTargetRequest{
			TargetHint:  req.TargetHint,
			ProjectHint: req.ProjectHint,
		}); liveErr == nil && liveRes.Outcome == voiceproto.ResolveOutcomeDenied {
			if alias, _ := ResolveMemoryAlias(ctx, d.memDeps, snap, req.TargetHint, req.ProjectHint, "", d.now()); alias != nil {
				req.TargetHint = alias.Entry.NormalizedValue
			}
		}
	}
	if d.continuity != nil {
		won, err := d.continuity.claimForDispatch(ctx, snap.UserID, req)
		if err != nil {
			return voiceproto.DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   voiceproto.ToolOutcomeDenied,
				Reason:    "voice continuity storage unavailable",
			}, nil
		}
		if !won {
			return voiceproto.DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   voiceproto.ToolOutcomeDenied,
				Reason:    "send intent superseded or already claimed",
			}, nil
		}
	}
	receipt, err := d.deps.DispatchDelegate(ctx, snap, req)
	if err == nil && d.continuity != nil {
		d.continuity.settleAfterDispatch(ctx, snap.UserID, receipt)
	}
	return receipt, err
}

func (d *delegateDispatcher) consumeAuthorization(req voiceproto.DispatchRequest) bool {
	auth := req.Authorization
	if !auth.Valid() {
		return false
	}
	if d.sessionID == "" || auth.SessionID() != d.sessionID {
		return false
	}
	if req.RequestID == "" || auth.RequestID() != req.RequestID {
		return false
	}
	if auth.AgentID() != req.PinnedAgentID {
		return false
	}
	nonce := auth.Nonce()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.consumedNonce == nil {
		d.consumedNonce = make(map[[16]byte]struct{})
	}
	if _, used := d.consumedNonce[nonce]; used {
		return false
	}
	if len(d.consumedNonce) >= maxConsumedAuthNonces {
		return false
	}
	d.consumedNonce[nonce] = struct{}{}
	return true
}

func (d *delegateDispatcher) Reconcile(ctx context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	snap := d.snapshot()
	receipt, err := d.deps.ReconcileDelegate(ctx, snap, requestID)
	if err == nil && d.continuity != nil {
		d.continuity.settleAfterReconcile(ctx, snap.UserID, receipt)
	}
	return receipt, err
}
