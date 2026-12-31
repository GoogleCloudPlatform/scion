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
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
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
// a new connection: hub.voice_mode is on and the configured provider can run
// the read round trip. An unconfigured or unknown provider cannot.
func (h *Handler) recallGrantable() bool {
	return h.deps.RecallEnabled() && h.providerCanRecall()
}

// providerCanRecall reports whether the configured provider can run the read
// round trip, independent of any experiment.
func (h *Handler) providerCanRecall() bool {
	if h.cfg.SessionFactory != nil {
		return true
	}
	return providerSupportsRecall(h.effectiveProvider().Mode)
}

// readKindsFor computes the read_context kinds enabled for one connection.
// Gating is per kind: the four reply-history kinds need RecallEnabled
// (hub.voice_mode), and inbox needs hub.voice_mode, web.inbox_dashboard, an
// interactive or dev human session and the negotiated inbox_read_v1 capability
// on the ext subprotocol. The transport recall capability is granted when the
// set is non-empty.
func (h *Handler) readKindsFor(ctx context.Context, snap AuthSnapshot, hello voiceproto.SessionHelloMessage, subprotocol string) []recall.Kind {
	ext := subprotocol == SubprotocolV1Ext
	legacy := h.recallGrantable()
	var kinds []recall.Kind
	switch {
	case subprotocol == SubprotocolV1Recall && legacy:
		kinds = recall.LegacyKinds()
	case ext && hello.HasCapability(voiceproto.CapabilityRecall):
		if legacy {
			kinds = recall.LegacyKinds()
		}
		if hello.HasCapability(voiceproto.CapabilityInboxReadV1) && h.providerCanRecall() {
			if id, ok := h.deps.(InboxDeps); ok && id.InboxReadAllowed(ctx, snap) {
				kinds = append(kinds, recall.KindInbox)
			}
		}
	}
	return kinds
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
	deps             Deps
	snapshot         func() AuthSnapshot
	memDeps          MemoryDeps
	memoryNegotiated func() bool
	clock            func() time.Time
}

func newSessionRecaller(deps Deps, snapshot func() AuthSnapshot) *sessionRecaller {
	return &sessionRecaller{deps: deps, snapshot: snapshot}
}

func (r *sessionRecaller) withMemory(memDeps MemoryDeps, memoryNegotiated func() bool, clock func() time.Time) *sessionRecaller {
	r.memDeps = memDeps
	r.memoryNegotiated = memoryNegotiated
	r.clock = clock
	return r
}

func (r *sessionRecaller) Read(ctx context.Context, q recall.Query) (recall.Facts, error) {
	return r.deps.ReadRecall(ctx, r.snapshot(), q)
}

// ReadWithMemory resolves personal memory aliases ahead of Deps.ReadRecall when
// memory is negotiated and enabled. Exact/unambiguous or ambiguous matches in
// the live directory ALWAYS beat aliases. Returns only the memory entries that
// actually participated in resolving the recall query.
func (r *sessionRecaller) ReadWithMemory(ctx context.Context, q recall.Query) (recall.Facts, []memory.UsedRef, []memory.HydratedEntry, int64, error) {
	snap := r.snapshot()
	if r.memDeps == nil || !r.memDeps.MemoryExperimentEnabled() || (r.memoryNegotiated != nil && !r.memoryNegotiated()) || q.SourceRef != nil {
		facts, err := r.deps.ReadRecall(ctx, snap, q)
		return facts, nil, nil, 0, err
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if r.clock != nil {
		now = r.clock().UTC().Truncate(time.Microsecond)
	}

	rewritten := q
	rewritten.Requests = make([]recall.FactRequest, len(q.Requests))
	copy(rewritten.Requests, q.Requests)

	var usedRefs []memory.UsedRef
	var usedEntries []memory.HydratedEntry
	var maxMemVer int64
	seenEntryID := make(map[string]bool)

	for i := range rewritten.Requests {
		fr := &rewritten.Requests[i]
		if fr.Kind != recall.KindReplies || strings.TrimSpace(fr.TargetHint) == "" {
			continue
		}
		// 1. Live directory match ALWAYS beats alias.
		liveRes, liveErr := r.deps.ResolveDelegateTarget(ctx, snap, voiceproto.ResolveTargetRequest{
			TargetHint:  fr.TargetHint,
			ProjectHint: fr.ProjectHint,
		})
		if liveErr != nil || liveRes.Outcome != voiceproto.ResolveOutcomeDenied {
			continue
		}
		// 2. Look up live-authorized memory alias.
		alias, _ := ResolveMemoryAlias(ctx, r.memDeps, snap, fr.TargetHint, fr.ProjectHint, "", now)
		if alias == nil {
			continue
		}
		fr.TargetHint = alias.Entry.NormalizedValue
		if !seenEntryID[alias.Entry.ID] {
			seenEntryID[alias.Entry.ID] = true
			usedRefs = append(usedRefs, alias.UsedRef)
			usedEntries = append(usedEntries, alias.Entry)
		}
		if alias.MemoryVersion > maxMemVer {
			maxMemVer = alias.MemoryVersion
		}
	}

	facts, err := r.deps.ReadRecall(ctx, snap, rewritten)
	if err != nil {
		return facts, nil, nil, 0, err
	}
	if facts.Status != recall.StatusOK {
		return facts, nil, nil, 0, nil
	}
	return facts, usedRefs, usedEntries, maxMemVer, nil
}

// maxCheckedSources bounds the per-source re-reads one CheckAccess call may
// make. A recall answer cites at most MaxFactRequests*MaxFactLimit facts, so a
// larger set is not a real answer and fails closed.
const maxCheckedSources = recall.MaxFactRequests * recall.MaxFactLimit

// citedSourceKey identifies one durable cited source. Sources are keyed by
// kind, agent and message, never by agent alone, so two messages from one
// sender are each re-checked.
type citedSourceKey struct {
	kind      recall.FactKind
	agentID   string
	messageID string
}

// sourceRequirement is what one cited durable source must still satisfy at
// release time. Duplicate cites of one source merge into the strictest
// requirement regardless of order.
type sourceRequirement struct {
	key citedSourceKey
	// requireVerified is set when any cite of a reply carried a verified
	// parent link; sent facts never require it.
	requireVerified bool
	quotedText      string
	truncated       bool
	// conflict is set when two cites of one source disagree on the quoted
	// text or truncation. No single re-read can match both, so it fails.
	conflict bool
}

// CheckAccess re-authorizes every distinct cited sender through the same seam
// that gates reply replay (CheckReplyAccess: live standing, agent not deleted,
// user-to-agent authorization), then re-reads every distinct cited durable
// reply or sent message through the exact source-ref read. A source passes
// only when it is still readable with the same identity, the same quoted text
// and truncation, and, for a reply cited with a verified parent link, a
// still-verified link. Anything else fails the check even when the sender is
// still readable. Any failure suppresses the answer.
func (r *sessionRecaller) CheckAccess(ctx context.Context, facts []recall.Fact) (bool, error) {
	snap := r.snapshot()
	for _, f := range facts {
		if f.Kind == recall.FactInbox {
			// The Inbox sentinel stands alone and re-runs the full per-read
			// predicate, not standing only.
			id, ok := r.deps.(InboxDeps)
			return ok && len(facts) == 1 && id.InboxReadAllowed(ctx, snap), nil
		}
	}
	seen := make(map[string]bool, len(facts))
	var sources []*sourceRequirement
	byKey := make(map[citedSourceKey]*sourceRequirement, len(facts))
	for _, f := range facts {
		if f.AgentID == "" {
			return false, nil
		}
		if key, ok := durableSourceKey(f); ok {
			req := byKey[key]
			if req == nil {
				req = &sourceRequirement{key: key, quotedText: f.QuotedText, truncated: f.Truncated}
				byKey[key] = req
				sources = append(sources, req)
			} else if req.quotedText != f.QuotedText || req.truncated != f.Truncated {
				req.conflict = true
			}
			if f.Kind == recall.FactReply && f.Verified {
				req.requireVerified = true
			}
		}
		if seen[f.AgentID] {
			continue
		}
		seen[f.AgentID] = true
		if !r.deps.CheckReplyAccess(ctx, snap, f.AgentID) {
			return false, nil
		}
	}
	if len(sources) > maxCheckedSources {
		return false, nil
	}
	for _, req := range sources {
		if req.conflict {
			return false, nil
		}
	}
	for _, req := range sources {
		ok, err := r.sourceStillReadable(ctx, snap, req)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// durableSourceKey reports the key of a cited durable reply or sent message.
// Agent-only facts (focus prechecks) and session-local unknown sends carry no
// message id and are covered by the sender check alone.
func durableSourceKey(f recall.Fact) (citedSourceKey, bool) {
	if f.Kind != recall.FactReply && f.Kind != recall.FactSent {
		return citedSourceKey{}, false
	}
	if strings.TrimSpace(f.MessageID) == "" {
		return citedSourceKey{}, false
	}
	return citedSourceKey{kind: f.Kind, agentID: f.AgentID, messageID: f.MessageID}, true
}

// sourceStillReadable re-reads exactly the cited source with the live auth
// snapshot. It reports true only for one ok fact with the same kind, agent and
// message id that also meets req's quoted text, truncation and parent-link
// requirements. It never calls a provider.
func (r *sessionRecaller) sourceStillReadable(ctx context.Context, snap AuthSnapshot, req *sourceRequirement) (bool, error) {
	kind := recall.KindReplies
	if req.key.kind == recall.FactSent {
		kind = recall.KindSent
	}
	got, err := r.deps.ReadRecall(ctx, snap, recall.Query{
		Requests:  []recall.FactRequest{{Kind: kind, Limit: 1, Exact: true}},
		SourceRef: &recall.SourceRef{MessageID: req.key.messageID, AgentID: req.key.agentID, Kind: req.key.kind},
		Exact:     true,
	})
	if err != nil {
		return false, err
	}
	if got.Status != recall.StatusOK || len(got.Facts) != 1 {
		return false, nil
	}
	g := got.Facts[0]
	if g.Kind != req.key.kind || g.AgentID != req.key.agentID || g.MessageID != req.key.messageID {
		return false, nil
	}
	if g.QuotedText != req.quotedText || g.Truncated != req.truncated {
		return false, nil
	}
	if req.requireVerified && !g.Verified {
		return false, nil
	}
	return true, nil
}

var (
	_ voiceproto.Recaller            = (*sessionRecaller)(nil)
	_ voiceproto.MemoryAwareRecaller = (*sessionRecaller)(nil)
)

// handleAskUpdateCardAction routes card.action(ask_update) through
// Session.HandleCardAction -> Session.GuardedSend asynchronously on workerWG so
// concurrent ask_update actions can settle independently (including out of
// order by action_id/request_id) without blocking the WebSocket read loop.
func (h *Handler) handleAskUpdateCardAction(
	connCtx context.Context,
	rec *SessionRecord,
	connEpoch uint64,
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
		items, ok := rec.Session.DrainOutboundOrderedIfEpoch(connEpoch)
		if !ok {
			return
		}
		for _, it := range items {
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
	connEpoch uint64,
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
	items, ok := rec.Session.DrainOutboundOrderedIfEpoch(connEpoch)
	if !ok {
		return
	}
	for _, it := range items {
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
