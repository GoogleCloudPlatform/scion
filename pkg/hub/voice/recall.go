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
	"sync"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// recallEligibleProviders lists the ProviderMode values whose adapters
// implement voiceproto.RecallProvider and honor RecallEnabled from
// buildSession. Adding another recall-capable provider mode only requires
// registering it here and passing RecallEnabled in buildSession.
var recallEligibleProviders = map[ProviderMode]bool{
	ProviderModeGemini:    true,
	ProviderModeOpenAI:    true,
	ProviderModeSimulator: true,
}

// providerSupportsRecall reports whether mode can run the recall read round trip.
func providerSupportsRecall(mode ProviderMode) bool {
	return recallEligibleProviders[mode]
}

// recallGrantable reports whether this Hub may grant the recall subprotocol on
// a new connection: hub.voice_recall is on and the configured provider can run
// the read round trip. An unconfigured or unknown provider cannot.
func (h *Handler) recallGrantable() bool {
	if !h.deps.RecallEnabled() {
		return false
	}
	if h.cfg.SessionFactory != nil {
		return true
	}
	return providerSupportsRecall(h.effectiveProvider().Mode)
}

// upgraderFor returns the WebSocket upgrader for one request. The recall
// subprotocol is offered only while it is grantable, so a client advertising it
// against a Hub with the experiment off silently falls back to an older
// subprotocol and never sees recall.
func (h *Handler) upgraderFor() *websocket.Upgrader {
	up := h.upgrader
	protos := []string{SubprotocolV1Ext}
	if h.recallGrantable() {
		protos = append(protos, SubprotocolV1Recall)
	}
	protos = append(protos, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	up.Subprotocols = protos
	return &up
}

// sessionRecaller is the voiceproto.Recaller for one session. It reads the
// live auth snapshot on every call so a reconnect or revocation is honored.
type sessionRecaller struct {
	deps     Deps
	snapshot func() AuthSnapshot
}

func newSessionRecaller(deps Deps, snapshot func() AuthSnapshot) *sessionRecaller {
	return &sessionRecaller{deps: deps, snapshot: snapshot}
}

func (r *sessionRecaller) Read(ctx context.Context, q recall.Query) (recall.Facts, error) {
	return r.deps.ReadRecall(ctx, r.snapshot(), q)
}

// CheckAccess re-authorizes every distinct cited sender through the same seam
// that gates reply replay (CheckReplyAccess: live standing, agent not deleted,
// user-to-agent authorization). Any failure suppresses the answer.
func (r *sessionRecaller) CheckAccess(ctx context.Context, facts []recall.Fact) (bool, error) {
	snap := r.snapshot()
	seen := make(map[string]bool, len(facts))
	for _, f := range facts {
		if f.AgentID == "" {
			return false, nil
		}
		if seen[f.AgentID] {
			continue
		}
		seen[f.AgentID] = true
		if !r.deps.CheckReplyAccess(ctx, snap, f.AgentID) {
			return false, nil
		}
	}
	return true, nil
}

var _ voiceproto.Recaller = (*sessionRecaller)(nil)

// handleAskUpdateCardAction routes card.action(ask_update) through
// Session.HandleCardAction -> Session.GuardedSend asynchronously on workerWG so
// concurrent ask_update actions can settle independently (including out of
// order by action_id/request_id) without blocking the WebSocket read loop.
func (h *Handler) handleAskUpdateCardAction(
	connCtx context.Context,
	rec *SessionRecord,
	m voiceproto.CardActionMessage,
	workerWG *sync.WaitGroup,
	flushMu *sync.Mutex,
	writeText func(voiceproto.Message) error,
	writeBinary func(voiceproto.AudioFrame) error,
) {
	if !h.deps.RecallEnabled() {
		_ = writeText(voiceproto.SessionErrorMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeSessionError,
			Epoch:       rec.Session.Epoch(),
			Code:        voiceproto.ErrCodeForbidden,
			Message:     "voice recall is disabled",
			Recoverable: true,
		})
		return
	}
	if err := m.Validate(); err != nil {
		_ = writeText(voiceproto.SessionErrorMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeSessionError,
			Epoch:       rec.Session.Epoch(),
			Code:        voiceproto.ErrCodeInvalidMessage,
			Message:     "unknown or ineligible ask_update action",
			Recoverable: true,
		})
		return
	}
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		// Every failure from HandleCardAction for a validated ask_update
		// enqueues its own SessionErrorMessage into rec.Session's outbound
		// queue before returning. Do not synthesize a fallback error if
		// DrainOutboundOrdered returns no SessionErrorMessage: another
		// concurrent flusher (sibling ask_update worker, read loop, or
		// onOutboundReady) may have already drained and written it.
		_ = rec.Session.HandleCardAction(connCtx, m)
		flushMu.Lock()
		defer flushMu.Unlock()
		for _, it := range rec.Session.DrainOutboundOrdered() {
			var werr error
			if it.Frame != nil {
				werr = writeBinary(*it.Frame)
			} else {
				werr = writeText(it.Message)
			}
			if werr != nil {
				return
			}
		}
	}()
}

// handleFocusCardAction routes card.action(focus) and card.action(clear_focus)
// through Session.HandleFocusCardAction without ever closing the WebSocket with
// 1002 on unknown, unauthorized, or unavailable selections.
func (h *Handler) handleFocusCardAction(
	connCtx context.Context,
	rec *SessionRecord,
	m voiceproto.CardActionMessage,
	flushMu *sync.Mutex,
	writeText func(voiceproto.Message) error,
	writeBinary func(voiceproto.AudioFrame) error,
) {
	if !h.deps.RecallEnabled() {
		flushMu.Lock()
		_ = writeText(voiceproto.SessionErrorMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeSessionError,
			Epoch:       rec.Session.Epoch(),
			Code:        voiceproto.ErrCodeFocusUnavailable,
			Message:     voiceproto.FocusUnavailableMessage,
			Recoverable: true,
		})
		flushMu.Unlock()
		return
	}
	// Stale epoch or refusal enqueues a recoverable session.error on the
	// session; never close the WebSocket with 1002.
	_ = rec.Session.HandleFocusCardAction(connCtx, m)
	flushMu.Lock()
	defer flushMu.Unlock()
	for _, it := range rec.Session.DrainOutboundOrdered() {
		var werr error
		if it.Frame != nil {
			werr = writeBinary(*it.Frame)
		} else {
			werr = writeText(it.Message)
		}
		if werr != nil {
			return
		}
	}
}
