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
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Handler serves GET /api/v1/voice/ws.
type Handler struct {
	deps            Deps
	cfg             Config
	registry        *SessionRegistry
	upgrader        websocket.Upgrader
	replyRendererMu sync.Mutex
	replyRenderer   replyrender.ReplyRenderer
	cueMemories     ProactiveCueMemoryRegistry
}

var errCardPlayForbidden = errors.New("card play reply access revoked")

// NewHandler constructs a Voice Mode WebSocket handler with a dedicated
// gorilla/websocket Upgrader enforcing CheckOrigin and scion.voice.v1
// subprotocol negotiation.
func NewHandler(deps Deps, cfg Config) *Handler {
	cfg = cfg.withDefaults()
	h := &Handler{
		deps:     deps,
		cfg:      cfg,
		registry: NewSessionRegistry(cfg),
	}
	h.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		Subprotocols:    []string{SubprotocolV1Ext, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1},
		CheckOrigin: func(r *http.Request) bool {
			return deps.CheckOrigin(r)
		},
	}
	return h
}

// Registry returns the handler's session registry (primarily for tests).
func (h *Handler) Registry() *SessionRegistry {
	return h.registry
}

// CloseAndEvictAll immediately closes all active WebSocket connections and
// evicts all retained voice sessions (used when hub.voice_mode is disabled or
// Hub Voice provider/endpoint/credential settings change).
func (h *Handler) CloseAndEvictAll(wsCode int, errCode, errMsg string) int {
	h.replyRendererMu.Lock()
	h.replyRenderer = nil
	h.replyRendererMu.Unlock()
	return h.registry.CloseAndEvictAll(wsCode, errCode, errMsg)
}

func (h *Handler) getReplyRenderer() replyrender.ReplyRenderer {
	if !h.deps.ReplyRendererEnabled() {
		return nil
	}
	if h.cfg.ReplyRenderer != nil {
		return h.cfg.ReplyRenderer
	}
	h.replyRendererMu.Lock()
	defer h.replyRendererMu.Unlock()
	if h.replyRenderer != nil {
		return h.replyRenderer
	}
	if h.cfg.ReplyRendererConfig != nil {
		h.replyRenderer = BuildReplyRenderer(h.cfg.ReplyRendererConfig())
		return h.replyRenderer
	}
	return nil
}

func (h *Handler) effectiveProvider() ProviderSelectionConfig {
	if h.cfg.ProviderConfig != nil {
		return h.cfg.ProviderConfig()
	}
	return ProviderSelectionConfig{
		Mode:   h.cfg.ProviderMode,
		Gemini: h.cfg.Gemini,
		OpenAI: h.cfg.OpenAI,
	}
}

func (h *Handler) logger() *slog.Logger {
	if h.deps != nil {
		if l := h.deps.Logger(); l != nil {
			return l
		}
	}
	return slog.Default()
}

// ServeHTTP enforces all pre-upgrade checks (method, experiment, query string,
// strict same-origin, human-only principal admission, WebSocket upgrade &
// subprotocol, and per-user concurrency limit) before upgrading to WebSocket.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	diag := newConnDiagTracker(h.logger(), h.cfg.Clock)
	rejectHTTP := func(status int, code, msg string, reason CloseReason) {
		w.Header().Set(VoiceRefHeader, diag.ConnRef())
		writeJSONError(w, status, code, msg)
		diag.LogHTTPRejected(DiagStageHTTPAdmit, status, reason)
	}

	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		rejectHTTP(http.StatusMethodNotAllowed, "method_not_allowed", "only GET is allowed on /api/v1/voice/ws", CloseReasonHTTPMethodNotAllowed)
		return
	}
	if !h.deps.ExperimentEnabled() {
		rejectHTTP(http.StatusNotFound, "experiment_disabled", "voice mode is not enabled", CloseReasonHTTPExperimentDisabled)
		return
	}
	if r.URL.RawQuery != "" {
		rejectHTTP(http.StatusBadRequest, "invalid_request", "query parameters are not permitted on /api/v1/voice/ws", CloseReasonHTTPQueryRejected)
		return
	}
	if !h.deps.CheckOrigin(r) {
		rejectHTTP(http.StatusForbidden, "origin_forbidden", "cross-origin or invalid origin WebSocket upgrade rejected", CloseReasonHTTPOriginRejected)
		return
	}

	admit := h.deps.AdmitRequest(r)
	if admit.Status != http.StatusOK {
		status := admit.Status
		if status == 0 {
			status = http.StatusForbidden
		}
		code := admit.Code
		if code == "" {
			code = "forbidden"
		}
		msg := admit.Message
		if msg == "" {
			msg = "voice endpoint access denied"
		}
		reason := CloseReasonHTTPForbidden
		if status == http.StatusUnauthorized {
			reason = CloseReasonHTTPUnauthorized
		}
		rejectHTTP(status, code, msg, reason)
		return
	}
	diag.SetUserID(admit.Snapshot.UserID)

	if !websocket.IsWebSocketUpgrade(r) {
		rejectHTTP(http.StatusBadRequest, "invalid_request", "WebSocket upgrade required", CloseReasonHTTPUpgradeRequired)
		return
	}
	if protos := websocket.Subprotocols(r); len(protos) > 0 && !slices.Contains(protos, SubprotocolV1) && !slices.Contains(protos, SubprotocolV1Feed) && !slices.Contains(protos, SubprotocolV1FeedTimeZone) && !slices.Contains(protos, SubprotocolV1Recall) && !slices.Contains(protos, SubprotocolV1Ext) {
		rejectHTTP(http.StatusBadRequest, "unsupported_subprotocol", "Sec-WebSocket-Protocol must include scion.voice.v1", CloseReasonHTTPSubprotocolUnsupported)
		return
	}

	if err := h.registry.AcquireConn(admit.Snapshot.UserID); err != nil {
		rejectHTTP(http.StatusTooManyRequests, "rate_limited", "concurrent voice connection limit exceeded", CloseReasonHTTPConcurrencyLimit)
		return
	}
	defer h.registry.ReleaseConn(admit.Snapshot.UserID)

	diag.SetStage(DiagStageWSUpgrade)
	w.Header().Set(VoiceRefHeader, diag.ConnRef())
	conn, err := h.upgraderFor().Upgrade(w, r, http.Header{VoiceRefHeader: {diag.ConnRef()}})
	if err != nil {
		// Upgrader already wrote the HTTP error response.
		diag.LogHTTPRejected(DiagStageWSUpgrade, 0, CloseReasonHTTPUpgradeFailed)
		return
	}
	conn.SetReadLimit(h.cfg.MaxWSReadBytes)

	h.serveConn(r.Context(), conn, admit.Snapshot, diag)
}

func (h *Handler) newContinuityHooks(state *continuityState) *continuityHooks {
	if h.cfg.ContinuityStore == nil {
		return nil
	}
	return &continuityHooks{
		store:           h.cfg.ContinuityStore,
		state:           state,
		clock:           h.cfg.Clock,
		reconcileWindow: h.cfg.ReconcileWindow,
		publish:         h.cfg.PublishContinuityHint,
		logger:          h.logger(),
	}
}

func (h *Handler) buildSession(
	ctx context.Context,
	snap AuthSnapshot,
	snapBox *authSnapshotBox,
	sessionID string,
	recallNegotiated bool,
	sessCfg voiceproto.SessionConfig,
) (*voiceproto.Session, func(), error) {
	return h.buildSessionWithContinuity(ctx, snap, snapBox, nil, sessionID, recallNegotiated, sessCfg, false)
}

func (h *Handler) buildSessionWithContinuity(
	ctx context.Context,
	snap AuthSnapshot,
	snapBox *authSnapshotBox,
	contState *continuityState,
	sessionID string,
	recallNegotiated bool,
	sessCfg voiceproto.SessionConfig,
	memoryNegotiated bool,
) (*voiceproto.Session, func(), error) {
	if snapBox != nil {
		snapBox.Set(snap)
	}

	getSnap := func() AuthSnapshot {
		if snapBox != nil {
			return snapBox.Get()
		}
		return snap
	}

	var memSnap memory.MemorySnapshot
	memDeps, hasMemDeps := h.deps.(MemoryDeps)
	wireMemory := memoryNegotiated && hasMemDeps && memDeps.MemoryExperimentEnabled()
	if wireMemory {
		memSnap = HydrateVoiceMemory(ctx, memDeps, snap, "", h.cfg.MemoryConfig, h.cfg.Clock())
		h.logger().Info("voice memory hydrated",
			"session_id", sessionID,
			"user_id", snap.UserID,
			"state", string(memSnap.State),
			"memory_version", memSnap.Version,
			"loaded_count", memSnap.LoadedCount,
			"saved_count", memSnap.SavedCount,
			"estimated_tokens", memSnap.EstimatedTokens,
			"serialized_bytes", memSnap.SerializedBytes,
			"hydration_ms", memSnap.HydrationMs,
		)
	}

	attachMemory := func(sess *voiceproto.Session) {
		if sess == nil || !hasMemDeps || memDeps.MemoryStore() == nil {
			return
		}
		if wireMemory {
			sess.SetMemorySnapshot(memSnap)
		}
		// Install memory hooks unconditionally whenever MemoryDeps is available
		// (Session gates proposal/card actions by memoryNegotiated and Layer-3
		// VerifyBeforeEmit by active entries) so a retained session reattaching
		// off -> on always has full Layer-3 live-authz fencing and proposal hooks.
		sess.SetMemoryHooks(voiceproto.MemorySessionHooks{
			PrepareProposal: func(pctx context.Context, call memory.ProposeMemoryCall) (voiceproto.MemoryProposalPrepareResult, error) {
				return PrepareMemoryProposal(pctx, memDeps, getSnap(), "", call, h.cfg.Clock())
			},
			VerifyBeforeEmit: func(vctx context.Context, turnMemVer int64, turnSnap memory.MemorySnapshot) (bool, memory.MemorySnapshot, voiceproto.MemoryInvalidatedReason, []string) {
				return VerifyTurnMemoryBeforeEmit(vctx, memDeps, getSnap(), "", h.cfg.MemoryConfig, h.cfg.Clock(), turnMemVer, turnSnap)
			},
			RetryHydrate: func(rctx context.Context) (memory.MemorySnapshot, error) {
				return HydrateVoiceMemory(rctx, memDeps, getSnap(), "", h.cfg.MemoryConfig, h.cfg.Clock()), nil
			},
			ListMemory: func(lctx context.Context) (voiceproto.MemoryListResult, error) {
				return ListAuthorizedMemorySummary(lctx, memDeps, getSnap(), h.cfg.Clock()), nil
			},
		})
	}

	if h.cfg.SessionFactory != nil {
		sess := h.cfg.SessionFactory(sessionID, sessCfg)
		attachMemory(sess)
		return sess, func() {
			if sess != nil {
				sess.Close()
			}
		}, nil
	}

	sel := h.effectiveProvider()
	switch sel.Mode {
	case ProviderModeSimulator:
		if h.cfg.ContinuityStore != nil && h.deps != nil {
			getSnap := func() AuthSnapshot {
				if snapBox != nil {
					return snapBox.Get()
				}
				return snap
			}
			reconciler := newDelegateDispatcher(h.deps, getSnap, sessionID).withContinuity(h.newContinuityHooks(contState))
			sess := newSimSessionWithReconciler(sessionID, sessCfg, reconciler)
			return sess, sess.Close, nil
		}
		sess := NewDefaultSimSession(sessionID, sessCfg)
		attachMemory(sess)
		return sess, sess.Close, nil

	case ProviderModeGemini:
		geminiCfg := sel.Gemini
		if geminiCfg.CredentialLookup == nil {
			return nil, nil, ErrProviderNotConfigured
		}
		if secret, err := geminiCfg.CredentialLookup(ctx); err != nil || strings.TrimSpace(secret) == "" {
			return nil, nil, ErrProviderNotConfigured
		}
		dir, err := h.deps.ListAuthorizedDirectory(ctx, snap)
		if err != nil {
			return nil, nil, err
		}
		voiceName := geminiCfg.VoiceName
		if h.cfg.ResolveEffectiveVoice != nil {
			res := h.cfg.ResolveEffectiveVoice(ctx, snap.UserID, sel.Mode, geminiCfg.Model)
			voiceName = res.EffectiveVoice
		}
		inboxReadAvail := false
		if inboxDeps, ok := h.deps.(InboxDeps); ok && inboxDeps.InboxReadAllowed(ctx, snap) {
			inboxReadAvail = true
		}
		callerCanOpenInbox := inboxReadAvail
		authAgents := 0
		for _, a := range dir {
			if a.Allowed {
				authAgents++
			}
		}
		catFacts := catalog.SessionFacts{
			Revision:                       1,
			Provider:                       "gemini",
			RecallEnabled:                  recallNegotiated,
			InboxReadAvailable:             inboxReadAvail,
			ProjectCountReadAvailable:      recallNegotiated,
			MemoryEnabled:                  wireMemory,
			MemorySnapshotLoaded:           len(memSnap.Entries) > 0,
			EnforcePreSendGround:           sessCfg.EnforcePreSendGround,
			AuthorizedAgentCount:           authAgents,
			CallerCanOpenInbox:             callerCanOpenInbox,
			ProviderSupportsRecall:         true,
			ProviderSupportsProposeMemory:  true,
			ProviderSupportsListMemory:     true,
			ProviderSupportsMemoryContext:  true,
			ProviderHasVerifiedSpeechInput: false,
			ClientSupportsRecall:           recallNegotiated,
			ClientSupportsMemory:           wireMemory,
		}
		catSnap := catalog.Resolve(catFacts)
		adapter, err := gemini.NewAdapter(gemini.Config{
			EndpointURL:      geminiCfg.EndpointURL,
			Model:            geminiCfg.Model,
			VoiceName:        voiceName,
			ThinkingLevel:    geminiCfg.ThinkingLevel,
			CredentialLookup: geminiCfg.CredentialLookup,
			Directory:        dir,
			RecallEnabled:    recallNegotiated,
			ReadKinds:        sessCfg.ReadKinds,
			MemoryEnabled:    wireMemory,
			Memory:           memSnap,
			Catalog:          &catSnap,
			SpokenPlayTool:   true,
			RequireTLS:       !geminiCfg.AllowInsecureLoopbackWS,
			TurnTimeout:      geminiCfg.TurnTimeout,
		})
		if err != nil {
			return nil, nil, ErrProviderNotConfigured
		}
		prov := &rateLimitedProvider{
			inner:    adapter,
			registry: h.registry,
			userID:   snap.UserID,
		}
		disp := newDelegateDispatcher(h.deps, getSnap, sessionID).withContinuity(h.newContinuityHooks(contState))
		sessCfg.Directory = dir
		sessCfg.CatalogFacts = &catFacts
		sessCfg.DiagProvider = "gemini"
		sess := voiceproto.NewSession(prov, disp, sessCfg)
		if hasMemDeps {
			disp.withMemory(memDeps, sess.MemoryNegotiated, h.cfg.Clock)
		}
		attachMemory(sess)
		onClose := func() {
			sess.Close()
			_ = adapter.Close()
		}
		return sess, onClose, nil

	case ProviderModeOpenAI:
		openaiCfg := sel.OpenAI
		if openaiCfg.CredentialLookup == nil {
			return nil, nil, ErrProviderNotConfigured
		}
		if !openaiCfg.AllowInsecureLoopbackWS && !openai.IsCanonicalEndpointURL(openaiCfg.EndpointURL) {
			return nil, nil, ErrProviderNotConfigured
		}
		if secret, err := openaiCfg.CredentialLookup(ctx); err != nil || strings.TrimSpace(secret) == "" {
			return nil, nil, ErrProviderNotConfigured
		}
		dir, err := h.deps.ListAuthorizedDirectory(ctx, snap)
		if err != nil {
			return nil, nil, err
		}
		voiceName := openaiCfg.VoiceName
		if h.cfg.ResolveEffectiveVoice != nil {
			res := h.cfg.ResolveEffectiveVoice(ctx, snap.UserID, sel.Mode, openaiCfg.Model)
			voiceName = res.EffectiveVoice
		}
		inboxReadAvail := false
		if inboxDeps, ok := h.deps.(InboxDeps); ok && inboxDeps.InboxReadAllowed(ctx, snap) {
			inboxReadAvail = true
		}
		callerCanOpenInbox := inboxReadAvail
		authAgents := 0
		for _, a := range dir {
			if a.Allowed {
				authAgents++
			}
		}
		catFacts := catalog.SessionFacts{
			Revision:                       1,
			Provider:                       "openai",
			RecallEnabled:                  recallNegotiated,
			InboxReadAvailable:             inboxReadAvail,
			ProjectCountReadAvailable:      recallNegotiated,
			MemoryEnabled:                  wireMemory,
			MemorySnapshotLoaded:           len(memSnap.Entries) > 0,
			EnforcePreSendGround:           sessCfg.EnforcePreSendGround,
			AuthorizedAgentCount:           authAgents,
			CallerCanOpenInbox:             callerCanOpenInbox,
			ProviderSupportsRecall:         true,
			ProviderSupportsProposeMemory:  true,
			ProviderSupportsListMemory:     true,
			ProviderSupportsMemoryContext:  true,
			ProviderHasVerifiedSpeechInput: true,
			ClientSupportsRecall:           recallNegotiated,
			ClientSupportsMemory:           wireMemory,
		}
		catSnap := catalog.Resolve(catFacts)
		adapter, err := openai.NewAdapter(openai.Config{
			EndpointURL:      openaiCfg.EndpointURL,
			Model:            openaiCfg.Model,
			VoiceName:        voiceName,
			CredentialLookup: openaiCfg.CredentialLookup,
			Directory:        dir,
			RecallEnabled:    recallNegotiated,
			MemoryEnabled:    wireMemory,
			Memory:           memSnap,
			ReadKinds:        sessCfg.ReadKinds,
			Catalog:          &catSnap,
			SpokenPlayTool:   true,
			RequireTLS:       !openaiCfg.AllowInsecureLoopbackWS,
			TurnTimeout:      openaiCfg.TurnTimeout,
			// Bound to the current turn: a late final transcript is awaited
			// instead of sealing empty evidence at response.done.
			EvidenceWaitTimeout: openai.DefaultEvidenceWaitTimeout,
		})
		if err != nil {
			return nil, nil, ErrProviderNotConfigured
		}
		prov := &rateLimitedProvider{
			inner:    adapter,
			registry: h.registry,
			userID:   snap.UserID,
		}
		disp := newDelegateDispatcher(h.deps, getSnap, sessionID).withContinuity(h.newContinuityHooks(contState))
		sessCfg.Directory = dir
		sessCfg.CatalogFacts = &catFacts
		sessCfg.DiagProvider = "openai"
		sess := voiceproto.NewSession(prov, disp, sessCfg)
		if hasMemDeps {
			disp.withMemory(memDeps, sess.MemoryNegotiated, h.cfg.Clock)
		}
		attachMemory(sess)
		onClose := func() {
			sess.Close()
			_ = adapter.Close()
		}
		return sess, onClose, nil

	default:
		return nil, nil, ErrProviderNotConfigured
	}
}

func (h *Handler) isSimulatorMode() bool {
	sel := h.effectiveProvider()
	return sel.Mode == ProviderModeSimulator || (sel.Mode == ProviderModeUnconfigured && h.cfg.SessionFactory != nil)
}

func (h *Handler) serveConn(reqCtx context.Context, conn *websocket.Conn, snap AuthSnapshot, diag *connDiagTracker) {
	connCtx, cancelConn := context.WithCancel(reqCtx)
	defer cancelConn()
	if diag == nil {
		diag = newConnDiagTracker(h.logger(), h.cfg.Clock)
		diag.SetUserID(snap.UserID)
	}
	diag.SetSubprotocol(conn.Subprotocol())
	defer diag.LogClose()

	var writeMu sync.Mutex
	var flushMu sync.Mutex
	var closeOnce sync.Once
	var closedByServer atomic.Bool
	var evictOnExit atomic.Bool
	var leaseCtrl *playbackLeaseController
	var proactiveSched *ProactiveScheduler
	var extNegotiated bool
	var continuityNegotiated bool
	var proactiveNegotiated bool
	var readyUnresolvedIntents []voiceproto.UnresolvedIntentSummary
	var readyProactiveProj *ProactiveReadyProjection

	writeText := func(msg voiceproto.Message) error {
		payload, err := voiceproto.MarshalMessage(msg)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(h.cfg.WriteWait))
		return conn.WriteMessage(websocket.TextMessage, payload)
	}

	writeBinary := func(frame voiceproto.AudioFrame) error {
		payload, err := voiceproto.EncodeAudioFrame(frame)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(h.cfg.WriteWait))
		return conn.WriteMessage(websocket.BinaryMessage, payload)
	}

	sendClose := func(wsCode int, reason string) {
		closeOnce.Do(func() {
			closedByServer.Store(true)
			writeMu.Lock()
			_ = conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(wsCode, reason),
				time.Now().Add(h.cfg.WriteWait),
			)
			writeMu.Unlock()
			_ = conn.Close()
		})
	}

	closeWithReason := func(epoch uint64, stage DiagStage, errCode voiceproto.ErrorCode, msg string, wsCode int, reason CloseReason) {
		diag.RecordClose(stage, wsCode, reason, InitiatingSideServer, true, false)
		if !closedByServer.Load() {
			errMsg := voiceproto.SessionErrorMessage{
				V:           voiceproto.ProtocolVersion,
				Type:        voiceproto.TypeSessionError,
				Epoch:       epoch,
				Code:        errCode,
				Message:     msg,
				Recoverable: false,
			}
			if diag.DiagV1() {
				errMsg.SupportRef = diag.ConnRef()
				errMsg.CloseReason = ExternalCloseReason(reason)
			}
			_ = writeText(errMsg)
		}
		sendClose(wsCode, string(errCode))
	}

	closeForStanding := func(epoch uint64, stage DiagStage, res StandingResult) {
		evictOnExit.Store(true)
		switch res {
		case StandingExperimentDisabled:
			closeWithReason(epoch, stage, voiceproto.ErrCodeExperimentDisabled, "voice mode disabled", WSCloseExperimentOff, CloseReasonExperimentDisabled)
		case StandingForbidden:
			closeWithReason(epoch, stage, voiceproto.ErrCodeForbidden, "account access revoked", WSCloseForbidden, CloseReasonForbidden)
		case StandingTokenExpired:
			closeWithReason(epoch, stage, voiceproto.ErrCodeUnauthorized, "unauthorized", WSCloseUnauthorized, CloseReasonExpired)
		case StandingRevoked:
			closeWithReason(epoch, stage, voiceproto.ErrCodeUnauthorized, "unauthorized", WSCloseUnauthorized, CloseReasonRevoked)
		default:
			closeWithReason(epoch, stage, voiceproto.ErrCodeUnauthorized, "unauthorized", WSCloseUnauthorized, CloseReasonVerificationUnavailable)
		}
		cancelConn()
	}

	emitLeaseStatus := func(rec *SessionRecord, owner bool, gen int64, reason string) {
		if !continuityNegotiated || rec == nil {
			return
		}
		var holderLabel string
		if !owner && (reason == "taken_over" || reason == "active_elsewhere") {
			holderLabel = "another tab or device"
		}
		_ = writeText(voiceproto.PlaybackLeaseMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypePlaybackLease,
			Epoch:       rec.Session.Epoch(),
			Owner:       owner,
			Generation:  gen,
			Reason:      reason,
			HolderLabel: holderLabel,
		})
	}

	writeRecoverableError := func(rec *SessionRecord, errMsg voiceproto.SessionErrorMessage, replyRef string) error {
		if diag.DiagV1() {
			if errMsg.SupportRef == "" {
				errMsg.SupportRef = diag.ConnRef()
			}
		} else {
			errMsg.SupportRef = ""
			errMsg.CloseReason = ""
			errMsg.SpeechFailedReason = ""
		}
		err := writeText(errMsg)
		if err == nil && errMsg.Recoverable {
			diag.LogRecoverableError(errMsg.Code, errMsg.Stage, SpeechFailedReason(errMsg.SpeechFailedReason), rec.TurnRefForRequest(errMsg.RequestID), replyRef)
		}
		return err
	}

	flushReplyAcks := func(rec *SessionRecord) {
		for _, ack := range rec.Session.DrainReplyAcks() {
			replyRef := rec.EnsureReplyRef(ack.MessageID)
			linkedTurnRef := rec.LinkedTurnRefForReply(ack.MessageID)
			trigger := diag.ReplyTrigger(ack.MessageID)
			ackOutcome := ReplyAckOutcomeUnknown
			if replyID, _, ok := rec.ReplyMeta(ack.MessageID); ok && replyID != "" {
				if err := h.deps.AckPendingReply(connCtx, snap, replyID, "acknowledged", string(ack.Action)); err == nil {
					ackOutcome = ReplyAckOutcomeOK
				} else if !errors.Is(err, store.ErrNotFound) && rec.Session.ReplyStateNegotiated() {
					_ = writeRecoverableError(rec, voiceproto.SessionErrorMessage{
						V:           voiceproto.ProtocolVersion,
						Type:        voiceproto.TypeSessionError,
						Epoch:       rec.Session.Epoch(),
						Code:        voiceproto.ErrCodeAckFailed,
						Message:     "failed to persist reply acknowledgement",
						Recoverable: true,
						MessageID:   ack.MessageID,
					}, replyRef)
				}
			}
			if leaseCtrl != nil && leaseCtrl.Enabled() && string(ack.Action) == "completed" {
				leaseCtrl.FinishActiveAttempt(connCtx, ack.MessageID, store.VoicePlaybackAttemptCompleted)
			}
			diag.LogReplyStage("voice.handler", DiagStageReplyAcknowledged, DiagOutcomeOK, trigger, replyRef, linkedTurnRef, "",
				"reply_ack", string(ackOutcome),
			)
		}
		for _, recapAck := range rec.Session.DrainReplyRecapAcks() {
			func(ev voiceproto.ReplyRecapAckEvent) {
				if ev.Release != nil {
					defer ev.Release()
				}
				replyIDs := make([]string, 0, len(ev.MessageIDs))
				for _, mid := range ev.MessageIDs {
					if rid, _, ok := rec.ReplyMeta(mid); ok && rid != "" {
						replyIDs = append(replyIDs, rid)
					}
				}
				if len(replyIDs) > 0 {
					if err := h.deps.MarkRepliesRecapped(connCtx, rec.CurrentAuthSnapshot(), replyIDs, ev.Outcome); err != nil {
						h.logger().Warn("failed to persist voice catch-up recap outcome",
							"session_id", rec.SessionID,
							"user_id", snap.UserID,
							"outcome", ev.Outcome,
							"reply_count", len(replyIDs),
							"error", err,
						)
					}
				}
			}(recapAck)
		}
	}

	// connEpoch is the epoch this connection's session.hello produced (0 until
	// then). Outbound flushing, turn execution, and disconnect teardown are
	// fenced to this epoch so a superseded connection cannot steal a
	// successor's outbound messages, run its turns, or disconnect it.
	var connEpoch atomic.Uint64
	var checkAutoPlayback func(context.Context) (bool, string)

	flushOutbound := func(rec *SessionRecord) error {
		var autoDeniedReason string
		var autoChecked, autoAllowed bool
		var autoReason string
		allowAutoPlayback := func() (bool, string) {
			if !autoChecked {
				autoAllowed, autoReason = checkAutoPlayback(connCtx)
				autoChecked = true
			}
			return autoAllowed, autoReason
		}
		defer func() {
			if autoDeniedReason != "" {
				if leaseCtrl != nil && leaseCtrl.Enabled() {
					leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
				}
				rec.Session.InterruptActiveAutomaticPlayback(autoDeniedReason)
			}
		}()
		flushMu.Lock()
		defer flushMu.Unlock()
		epoch := connEpoch.Load()
		if epoch == 0 {
			return nil
		}
		items, ok := rec.Session.DrainOutboundOrderedIfEpoch(epoch)
		if !ok {
			return nil
		}
		// Write in emitted order so a cue's binary frames are never reordered
		// past a following playback.start. Frames are still dropped while the
		// user is speaking (barge-in), if playback lease ownership is lost, or
		// if automatic playback eligibility (mute, quiet hours, announcements)
		// is denied right before frame release.
		var leaseLostDrop bool
		var autoDeniedDrop bool
		for _, it := range items {
			if it.Frame != nil {
				if rec.Session.HasActiveInput() || leaseLostDrop || autoDeniedDrop {
					continue
				}
				if checkAutoPlayback != nil && rec.Session.IsAutomaticPlaybackGeneration(it.Frame.Generation) {
					if ok, reason := allowAutoPlayback(); !ok {
						autoDeniedDrop = true
						autoDeniedReason = reason
						continue
					}
				}
				if leaseCtrl != nil && leaseCtrl.Enabled() {
					ok, lostNow, gen, reason := leaseCtrl.VerifyForFrameRelease(connCtx)
					if !ok {
						leaseLostDrop = true
						if lostNow {
							leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							rec.Session.InterruptActivePlayback("playback_lease_lost")
							emitLeaseStatus(rec, false, gen, reason)
						}
						continue
					}
				}
				if err := writeBinary(*it.Frame); err != nil {
					return err
				}
				continue
			}
			m := it.Message
			if pbStart, ok := m.(voiceproto.PlaybackStartMessage); ok {
				if autoDeniedDrop && rec.Session.IsAutomaticPlaybackGeneration(pbStart.Generation) {
					continue
				}
				if checkAutoPlayback != nil && rec.Session.IsAutomaticPlaybackGeneration(pbStart.Generation) {
					if ok, reason := allowAutoPlayback(); !ok {
						autoDeniedDrop = true
						autoDeniedReason = reason
						continue
					}
				}
			}
			if pbStart, ok := m.(voiceproto.PlaybackStartMessage); ok && leaseCtrl != nil && leaseCtrl.Enabled() {
				if pbStart.Kind == voiceproto.PlaybackKindReply && len(pbStart.MessageIDs) > 0 {
					replyID, _, _ := rec.ReplyMeta(pbStart.MessageIDs[0])
					if replyID != "" {
						ok, lostNow, gen, reason := leaseCtrl.StartReplyAttempt(connCtx, replyID, pbStart.MessageIDs[0], pbStart.PlaybackID, pbStart.Generation)
						if !ok {
							leaseLostDrop = true
							rec.Session.InterruptActivePlayback("playback_lease_lost")
							if lostNow {
								emitLeaseStatus(rec, false, gen, reason)
							}
							continue
						}
					}
				} else {
					ok, lostNow, gen, reason := leaseCtrl.VerifyForFrameRelease(connCtx)
					if !ok {
						leaseLostDrop = true
						rec.Session.InterruptActivePlayback("playback_lease_lost")
						if lostNow {
							emitLeaseStatus(rec, false, gen, reason)
						}
						continue
					}
				}
			}
			if sr, ok := m.(voiceproto.SessionReadyMessage); ok && continuityNegotiated {
				cont, verified, contDegraded := rec.continuityState().Snapshot()
				leaseOwner, leaseGen, leaseDegraded := leaseCtrl.Status()
				sr.ContinuationID = cont.ContinuationToken
				sr.ContinuationVerified = verified
				sr.PlaybackOwner = &leaseOwner
				sr.PlaybackLeaseGeneration = leaseGen
				sr.ContinuityDegraded = contDegraded || leaseDegraded
				if len(readyUnresolvedIntents) > 0 {
					sr.UnresolvedIntents = readyUnresolvedIntents
				}
				m = sr
			}
			if sr, ok := m.(voiceproto.SessionReadyMessage); ok && proactiveNegotiated && readyProactiveProj != nil {
				accEn := readyProactiveProj.AccountEnabled
				devAllow := readyProactiveProj.DeviceAnnouncementsAllowed
				devMuted := readyProactiveProj.DeviceMuted
				pending := readyProactiveProj.PendingCount
				sr.ProactiveAccountEnabled = &accEn
				sr.ProactiveDeliveryMode = readyProactiveProj.DeliveryMode
				sr.DeviceAnnouncementsAllowed = &devAllow
				sr.DeviceMuted = &devMuted
				sr.ProactivePendingCount = &pending
				m = sr
			}
			if diag.DiagV1() {
				switch typed := m.(type) {
				case voiceproto.SessionReadyMessage:
					typed.DiagV1 = true
					typed.SupportRef = diag.ConnRef()
					m = typed
				case voiceproto.SessionErrorMessage:
					if typed.SupportRef == "" {
						typed.SupportRef = diag.ConnRef()
					}
					typed.TurnRef = rec.TurnRefForRequest(typed.RequestID)
					m = typed
				case voiceproto.ToolResultMessage:
					typed.TurnRef = rec.TurnRefForRequest(typed.RequestID)
					m = typed
				case voiceproto.CaptionUpdateMessage:
					typed.TurnRef = rec.TurnRefForRequest(typed.RequestID)
					m = typed
				case voiceproto.ReplyCardMessage:
					typed.ReplyRef = rec.EnsureReplyRef(typed.MessageID)
					if linked := rec.LinkedTurnRefForReply(typed.MessageID); linked != "unknown" {
						typed.LinkedTurnRef = linked
					}
					typed.PlayRef = diag.ActivePlayRef(typed.MessageID)
					m = typed
				}
			} else {
				switch typed := m.(type) {
				case voiceproto.SessionErrorMessage:
					typed.SupportRef = ""
					typed.CloseReason = ""
					typed.SpeechFailedReason = ""
					m = typed
				case voiceproto.ReplyCardMessage:
					typed.SpeechFailedReason = ""
					m = typed
				}
			}
			// Link the dispatch message_id to its turn_ref before the client can
			// learn the id, so a prompt reply never resolves as linked_turn_ref=unknown.
			if typed, ok := m.(voiceproto.ToolResultMessage); ok &&
				typed.Outcome == voiceproto.ToolOutcomeAccepted && typed.RequestID != "" && typed.MessageID != "" {
				rec.LinkDispatchMessage(typed.RequestID, typed.MessageID)
			}
			if err := writeText(m); err != nil {
				return err
			}
			switch typed := m.(type) {
			case voiceproto.SessionErrorMessage:
				if typed.Recoverable {
					diag.LogRecoverableError(typed.Code, typed.Stage, SpeechFailedReason(typed.SpeechFailedReason), rec.TurnRefForRequest(typed.RequestID), "")
				}
			case voiceproto.ReplyCardMessage:
				replyRef := rec.EnsureReplyRef(typed.MessageID)
				linkedTurnRef := rec.LinkedTurnRefForReply(typed.MessageID)
				trigger := diag.ReplyTrigger(typed.MessageID)
				cardAttrs := []any{"playback_state", SanitizeCardPlaybackState(typed.PlaybackState)}
				if typed.PlaybackState == voiceproto.CardPlaybackSpeechFailed && typed.SpeechFailedReason != "" {
					cardAttrs = append(cardAttrs, "speech_failed_reason", string(SanitizeSpeechFailedReason(SpeechFailedReason(typed.SpeechFailedReason))))
				}
				diag.LogReplyStage("voice.handler", DiagStageReplyCardWritten, DiagOutcomeOK, trigger, replyRef, linkedTurnRef, "", cardAttrs...)
				// Mark presented strictly after a successful card write. Presented
				// rows remain recoverable in ListDelegatePendingReplies until
				// explicit terminal ack (completed playback or explicit dismissal).
				if replyID, _, has := rec.ReplyMeta(typed.MessageID); has && replyID != "" {
					ackErr := h.deps.AckPendingReply(connCtx, snap, replyID, "presented", "card_written")
					outcome := DiagOutcomeOK
					if ackErr != nil {
						outcome = DiagOutcomeFailed
					}
					diag.LogReplyStage("voice.handler", DiagStageReplyPresentedWritten, outcome, trigger, replyRef, linkedTurnRef, "")
				}
			}
		}
		return nil
	}

	// Step 1: First message MUST be session.hello within HelloTimeout.
	diag.SetStage(DiagStageWSHelloRead)
	_ = conn.SetReadDeadline(time.Now().Add(h.cfg.HelloTimeout))
	msgType, rawHello, err := conn.ReadMessage()
	if err != nil {
		if errors.Is(err, websocket.ErrReadLimit) {
			diag.RecordClose(DiagStageWSHelloRead, websocket.CloseMessageTooBig, CloseReasonMessageTooBig, InitiatingSideServer, true, false)
			sendClose(websocket.CloseMessageTooBig, "message_too_big")
			return
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			diag.RecordClose(DiagStageWSHelloRead, websocket.CloseNormalClosure, CloseReasonHelloTimeout, InitiatingSideServer, true, false)
			sendClose(websocket.CloseNormalClosure, "hello_timeout")
			return
		}
		wsCode, reason, side := classifyReadClose(err)
		diag.RecordClose(DiagStageWSHelloRead, wsCode, reason, side, false, false)
		_ = conn.Close()
		return
	}
	diag.SetStage(DiagStageWSHelloValidate)
	if msgType != websocket.TextMessage {
		closeWithReason(0, DiagStageWSHelloValidate, voiceproto.ErrCodeInvalidMessage, "first message must be session.hello text frame", websocket.CloseProtocolError, CloseReasonProtocolError)
		return
	}
	decodedHello, err := voiceproto.UnmarshalMessage(rawHello)
	if err != nil {
		closeWithReason(0, DiagStageWSHelloValidate, voiceproto.ErrCodeInvalidMessage, "invalid session.hello message", websocket.CloseProtocolError, CloseReasonProtocolError)
		return
	}
	helloMsg, ok := decodedHello.(voiceproto.SessionHelloMessage)
	if !ok {
		closeWithReason(0, DiagStageWSHelloValidate, voiceproto.ErrCodeInvalidMessage, "first message must be session.hello", websocket.CloseProtocolError, CloseReasonProtocolError)
		return
	}
	diag.SetHello(string(helloMsg.ClientKind), helloMsg.HasCapability(voiceproto.CapabilityDiagnosticsV1))

	// Synchronous standing + experiment recheck before session.hello.
	diag.SetStage(DiagStageWSStandingCheck)
	if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
		closeForStanding(0, DiagStageWSStandingCheck, res)
		return
	}

	extNegotiated = conn.Subprotocol() == SubprotocolV1Ext
	readKinds := h.readKindsFor(connCtx, snap, helloMsg, conn.Subprotocol())
	recallNegotiated := len(readKinds) > 0
	timeZoneNegotiated := voiceproto.SubprotocolSupportsTimeZone(conn.Subprotocol())
	if (helloMsg.TimeZone != "" && !timeZoneNegotiated) || (helloMsg.HasExtFields() && !extNegotiated) {
		diag.SetStage(DiagStageWSHelloValidate)
		closeWithReason(0, DiagStageWSHelloValidate, voiceproto.ErrCodeInvalidMessage, "invalid session.hello message", websocket.CloseProtocolError, CloseReasonProtocolError)
		return
	}
	feedCorrelation := voiceproto.SubprotocolSupportsFeed(conn.Subprotocol())
	continuityNegotiated = extNegotiated && helloMsg.HasCapability(voiceproto.CapabilityContinuity)
	memDeps, hasMemDeps := h.deps.(MemoryDeps)
	memoryAllowed := hasMemDeps && memDeps.MemoryExperimentEnabled()
	memoryNegotiated := extNegotiated && memoryAllowed && helloMsg.HasCapability(voiceproto.CapabilityMemory)
	proactiveEnabled := h.cfg.ProactiveUpdatesEnabled != nil && h.cfg.ProactiveUpdatesEnabled()
	proactiveNegotiated = extNegotiated && proactiveEnabled && helloMsg.HasCapability(voiceproto.CapabilityProactive)

	diag.SetStage(DiagStageWSSessionAttach)
	handle := newConnHandle()
	pendingCont := &continuityState{}
	rec, prevSupersede, err := h.registry.AttachOrCreate(
		snap.UserID,
		snap.Identity,
		helloMsg.SessionID,
		handle,
		func(sessionID string, snapBox *authSnapshotBox) (*voiceproto.Session, func(), error) {
			return h.buildSessionWithContinuity(connCtx, snap, snapBox, pendingCont, sessionID, recallNegotiated, voiceproto.SessionConfig{
				SessionID:            sessionID,
				UserID:               snap.UserID,
				IdleTimeout:          h.cfg.IdleTimeout,
				Clock:                h.cfg.Clock,
				MaxTimelineEvents:    h.cfg.MaxTimelineEvents,
				MaxRetainedReplies:   h.cfg.MaxRetainedReplies,
				MaxUtteranceBytes:    h.cfg.MaxUtteranceBytes,
				FeedCorrelation:      feedCorrelation,
				MaxQueuedTurns:       h.cfg.MaxQueuedTurns,
				MaxQueuedTurnBytes:   h.cfg.MaxQueuedTurnBytes,
				EnforcePreSendGround: h.cfg.EnforcePreSendGround,
				DraftSink:            h.cfg.DraftSink,
				SpokenConfirm:        h.cfg.SpokenConfirm,
				ReadKinds:            readKinds,
			}, memoryNegotiated)
		},
	)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			closeWithReason(0, DiagStageWSSessionAttach, voiceproto.ErrCodeSessionNotFound, "session not found", websocket.ClosePolicyViolation, CloseReasonResumeMissing)
			return
		}
		if errors.Is(err, ErrProviderNotConfigured) {
			closeWithReason(0, DiagStageWSSessionAttach, voiceproto.ErrCodeProviderError, "voice provider is not configured", websocket.ClosePolicyViolation, CloseReasonProviderUnavailable)
			return
		}
		closeWithReason(0, DiagStageWSSessionAttach, voiceproto.ErrCodeInvalidMessage, "failed to attach session", websocket.CloseInternalServerErr, CloseReasonInternalError)
		return
	}
	diag.SetSession(rec.SessionID, "")
	// Refresh the live AuthSnapshot on the SessionRecord so reconnects to an
	// existing session_id propagate updated token expiry, session generation,
	// and identity caveats into the per-session delegate dispatcher.
	rec.SetAuthSnapshot(snap)
	rec.bindContinuity(pendingCont)
	deviceID := strings.TrimSpace(helloMsg.DeviceID)
	if deviceID == "" {
		deviceID = "vd_" + uuid.NewString()
	}
	reqContToken := ""
	if extNegotiated {
		reqContToken = strings.TrimSpace(helloMsg.ContinuationID)
	}
	h.attachContinuation(connCtx, rec, snap, reqContToken, deviceID)
	contSnap, _, _ := rec.continuityState().Snapshot()
	if continuityNegotiated && h.cfg.ContinuityStore != nil {
		leaseCtrl = newPlaybackLeaseController(
			h.cfg.ContinuityStore,
			snap.UserID,
			deviceID,
			strings.TrimSpace(helloMsg.InstallationID),
			contSnap.ID,
			h.cfg.HubInstanceID,
			h.cfg.PlaybackLeaseTTL,
			h.cfg.Clock,
			h.cfg.PublishContinuityHint,
			h.logger(),
		)
		leaseCtrl.InitOnHello(connCtx, extNegotiated, helloMsg.ClaimPlayback, helloMsg.Visible, helloMsg.AudioReady)
	}
	rec.Session.SetExtSubprotocol(extNegotiated)
	rec.Session.SetProactiveAllowed(proactiveEnabled)
	if h.cfg.ProactiveStore != nil {
		proactiveSched = NewProactiveScheduler(ProactiveSchedulerConfig{
			Store:                h.cfg.ProactiveStore,
			LeaseCtrl:            leaseCtrl,
			SessionRec:           rec,
			UserID:               snap.UserID,
			InstallationID:       strings.TrimSpace(helloMsg.InstallationID),
			Enabled:              h.cfg.ProactiveUpdatesEnabled,
			VerifyAccess:         h.cfg.VerifyProactiveSourceAccess,
			ReplyRenderer:        h.getReplyRenderer(),
			ReplyRendererEnabled: h.deps.ReplyRendererEnabled,
			Clock:                h.cfg.Clock,
			QuietGate:            h.cfg.ProactiveQuietGate,
			CatchUpWindow:        h.cfg.ProactiveCatchUpWindow,
			LeaseTTL:             h.cfg.PlaybackLeaseTTL,
			OnLeaseLost: func(gen int64, reason string) {
				emitLeaseStatus(rec, false, gen, reason)
			},
			PublishWake: h.cfg.PublishProactiveWake,
			Logger:      h.logger(),
			CueMemory:   h.cueMemories.ForOwner(snap.UserID, cueClockNow(h.cfg.Clock)),
		})
		if leaseCtrl != nil && leaseCtrl.Enabled() {
			if owner, gen, _ := leaseCtrl.Status(); owner && gen > 0 {
				proactiveSched.AbandonStaleAttempts(connCtx, gen)
			}
		}
		proactiveSched.TouchHeartbeat(connCtx)
		triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
			Store:        h.cfg.ProactiveStore,
			Deps:         h.deps,
			Snapshot:     rec.CurrentAuthSnapshot,
			UserID:       snap.UserID,
			VerifyAccess: h.cfg.VerifyProactiveSourceAccess,
			PublishWake:  h.cfg.PublishProactiveWake,
			Clock:        h.cfg.Clock,
		})
		rec.Session.SetProactiveTriager(triager)
		rec.Session.SetUnreadUpdatesCounter(unreadUpdatesCounterFor(triager))
		rec.Session.SetProactiveDigestObserver(
			proactiveSched.Metrics().RecordDigestHighlightsRead,
			proactiveSched.Metrics().RecordDigestDefer,
		)
	}
	if leaseCtrl != nil && leaseCtrl.Enabled() {
		rec.Session.SetPlaybackGate(func(ctx context.Context) bool {
			ok, lostNow, gen, reason := leaseCtrl.VerifyForSynthesis(ctx)
			if !ok && lostNow {
				emitLeaseStatus(rec, false, gen, reason)
			}
			return ok
		})
	} else {
		rec.Session.SetPlaybackGate(nil)
	}
	if h.cfg.ProactiveStore != nil {
		installID := strings.TrimSpace(helloMsg.InstallationID)
		checkAutoPlayback = func(ctx context.Context) (bool, string) {
			prefs, err := h.cfg.ProactiveStore.GetPreferences(ctx, snap.UserID)
			if err != nil || prefs == nil {
				return false, "preferences_unavailable"
			}
			if IsInQuietHours(prefs, h.cfg.Clock()) {
				return false, "quiet_hours"
			}
			if installID == "" {
				return false, "device_unknown"
			}
			perm, err := h.cfg.ProactiveStore.GetDevicePermission(ctx, snap.UserID, installID)
			if err != nil || perm == nil {
				return false, "device_permission_unavailable"
			}
			if !perm.AllowAnnouncements {
				return false, "announcements_off"
			}
			if perm.Muted {
				return false, "device_muted"
			}
			return true, ""
		}
		rec.Session.SetAutoPlaybackGate(func(ctx context.Context) bool {
			ok, _ := checkAutoPlayback(ctx)
			return ok
		})
	} else {
		rec.Session.SetAutoPlaybackGate(nil)
	}
	rec.Session.SetFeedCorrelation(feedCorrelation)
	recaller := newSessionRecaller(h.deps, rec.CurrentAuthSnapshot)
	if hasMemDeps {
		recaller.withMemory(memDeps, rec.Session.MemoryNegotiated, h.cfg.Clock)
	}
	rec.Session.SetRecall(recaller, recallNegotiated)
	rec.Session.SetRecallPlaybackCheckTimeout(h.cfg.RecallPlaybackCheckTimeout)
	rec.Session.SetReadKinds(readKinds)
	rec.Session.SetBrowserTimeZone(helloMsg.TimeZone)
	rec.Session.SetAutoTurnsAllowed(h.deps.AutoTurnsEnabled())
	// Both provider adapters declare play_pending_reply (SpokenPlayTool);
	// unverified providers declare navigation/list only and Session enforces
	// fail-closed rejection on unverified playback actions.
	rec.Session.SetSpokenPlayAllowed(true)
	rec.Session.SetAccessChecker(func(ctx context.Context, senderAgentID string) bool {
		return h.deps.CheckReplyAccess(ctx, rec.CurrentAuthSnapshot(), senderAgentID)
	})
	rec.Session.SetRecapClaimer(func(ctx context.Context, messageIDs []string) ([]string, func(), bool) {
		release, ok := h.registry.TryClaimRecap(snap.UserID, rec.SessionID)
		if !ok {
			return nil, nil, false
		}
		// Immediately recheck persisted store state and live access after
		// acquiring the claim to eliminate races across overlapping sets and
		// delayed durable writes.
		curSnap := rec.CurrentAuthSnapshot()
		persisted, err := h.deps.ListPendingReplies(ctx, curSnap)
		if err != nil {
			release()
			return nil, nil, false
		}
		persistedByMsg := make(map[string]ResolvedReply, len(persisted))
		for _, r := range persisted {
			persistedByMsg[r.Incoming.MessageID] = r
		}
		live := make([]string, 0, len(messageIDs))
		for _, mid := range messageIDs {
			r, exists := persistedByMsg[mid]
			if !exists || r.Incoming.Recapped || !r.Incoming.ParentVerified ||
				strings.TrimSpace(r.Incoming.SourceKey) == "" ||
				!r.Incoming.SensitivityChecked || r.Incoming.Sensitive {
				continue
			}
			if r.SenderAgentID == "" || !h.deps.CheckReplyAccess(ctx, curSnap, r.SenderAgentID) {
				continue
			}
			live = append(live, mid)
		}
		if len(live) < 2 {
			release()
			return nil, nil, false
		}
		return live, release, true
	})
	if h.deps.ReplyRendererEnabled() {
		rec.Session.SetReplyRenderer(h.getReplyRenderer(), snap.UserID, true)
	} else {
		rec.Session.SetReplyRenderer(nil, "", false)
	}
	rec.Session.SetExtSubprotocol(extNegotiated)
	rec.Session.SetMemoryAllowed(memoryAllowed)
	debugDeps, hasDebugDeps := h.deps.(DebugCaptureDeps)
	rec.Session.SetDebugTranscriptAllowed(extNegotiated && hasDebugDeps && debugDeps.DebugTranscriptGateEnabled())
	if !memoryNegotiated {
		rec.Session.ClearMemoryContext()
	} else if helloMsg.SessionID != "" && hasMemDeps && memDeps.MemoryExperimentEnabled() {
		// Retained-session reattach with memory negotiated: re-hydrate and
		// enable provider memory context so off -> on and on -> off -> on
		// transitions load current entries and advertise propose_memory.
		memSnap := HydrateVoiceMemory(connCtx, memDeps, snap, "", h.cfg.MemoryConfig, h.cfg.Clock())
		rec.Session.EnableMemoryContext(memSnap)
	}
	if prevSupersede != nil {
		prevSupersede()
	}

	// Subscribe to delayed-reply wake events BEFORE capturing reconnectCutoffAt
	// and listing pending rows so no wake firing during initial catch-up can be
	// missed or misclassified as backlog.
	replyWakeCh, replyWakeUnsub := h.deps.SubscribeReplyWakes(snap.UserID)
	if replyWakeUnsub == nil {
		replyWakeUnsub = func() {}
	}
	var continuityHintCh <-chan ContinuityHint
	continuityHintUnsub := func() {}
	if h.cfg.SubscribeContinuityHints != nil {
		ch, unsub := h.cfg.SubscribeContinuityHints(snap.UserID)
		continuityHintCh = ch
		if unsub != nil {
			continuityHintUnsub = unsub
		}
	}
	replyStateCh, replyStateUnsub := h.deps.SubscribeReplyStateChanges(snap.UserID)
	if replyStateUnsub == nil {
		replyStateUnsub = func() {}
	}
	var proactiveWakeCh <-chan ProactiveWakeEvent
	proactiveWakeUnsub := func() {}
	if h.cfg.SubscribeProactiveWakes != nil {
		ch, unsub := h.cfg.SubscribeProactiveWakes(snap.UserID)
		proactiveWakeCh = ch
		if unsub != nil {
			proactiveWakeUnsub = unsub
		}
	}
	reconnectCutoffAt := h.cfg.Clock()

	// Layer 1 push invalidation: subscribe to user.<uid>.voice.memory when
	// personal memory is negotiated.
	var memWakeCh <-chan MemoryWake
	memWakeUnsub := func() {}
	if memoryNegotiated && hasMemDeps {
		ch, unsub := memDeps.SubscribeMemoryInvalidations(snap.UserID)
		memWakeCh = ch
		if unsub != nil {
			memWakeUnsub = unsub
		}
	}

	unregisterOutbound := rec.Session.SetOnOutboundReady(func() {
		select {
		case <-connCtx.Done():
			return
		case <-handle.supersedeCh:
			return
		default:
		}
		_ = flushOutbound(rec)
	})
	unregisterReplyDiag := rec.Session.SetOnReplyDiag(func(ev voiceproto.ReplyDiagEvent) {
		replyRef := rec.EnsureReplyRef(ev.MessageID)
		linkedTurnRef := rec.LinkedTurnRefForReply(ev.MessageID)
		diag.LogSessionReplyEvent(ev, replyRef, linkedTurnRef)
	})

	unregisterTurnDiag := rec.Session.SetOnTurnDiag(func(ev voiceproto.TurnDiagEvent) {
		turnRef := rec.TurnRefForRequest(ev.RequestID)
		diag.LogTurnDiag(turnRef, ev)
		if ev.Stage == voiceproto.TurnDiagStageDispatch && turnRef != "" &&
			ev.DispatchOutcome == voiceproto.TurnDispatchClarify &&
			(ev.ExecutedOp == voiceproto.TurnOpClarify || ev.Receipt == voiceproto.ReceiptClassAmbiguous) {
			rec.SetClarifyOrigin(turnRef)
		}
	})

	var monitorWG sync.WaitGroup
	var workerWG sync.WaitGroup
	// revalidateRecallPlayback starts a re-authorization check of a playing
	// cited recall answer off the read and monitor loops, so a slow check
	// never delays Stop, input or disconnect handling. While it is pending the
	// Session holds back credit; the result is flushed when it arrives.
	revalidateRecallPlayback := func(rec *SessionRecord, minInterval time.Duration) {
		run, _ := rec.Session.BeginRecallPlaybackRevalidation(minInterval)
		if run == nil {
			return
		}
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			switch run(connCtx) {
			case voiceproto.RecallPlaybackAllowed, voiceproto.RecallPlaybackInterrupted:
				_ = flushOutbound(rec)
			}
		}()
	}
	cleanClose := false
	defer func() {
		unregisterOutbound()
		unregisterTurnDiag()
		cancelConn()
		replyWakeUnsub()
		continuityHintUnsub()
		memWakeUnsub()
		replyStateUnsub()
		proactiveWakeUnsub()
		monitorWG.Wait()
		workerWG.Wait()
		if proactiveSched != nil && cleanClose {
			proactiveSched.InterruptActive(context.Background(), "client_close")
		}
		if leaseCtrl != nil && leaseCtrl.Enabled() && cleanClose {
			leaseCtrl.FinishActiveAttempt(context.Background(), "", store.VoicePlaybackAttemptInterrupted)
			leaseCtrl.Release(context.Background())
		}
		stillOwner := h.registry.Detach(rec.SessionID, handle)
		if evictOnExit.Load() {
			rec.Session.Disconnect()
			h.registry.Evict(rec.SessionID)
		} else if stillOwner && !cleanClose {
			rec.Session.DisconnectIfEpoch(connEpoch.Load())
		}
		unregisterReplyDiag()
		_ = conn.Close()
		h.logger().Info("voice session closed",
			"session_id", rec.SessionID,
			"user_id", snap.UserID,
			"client_kind", string(helloMsg.ClientKind),
			"epoch", rec.Session.Epoch(),
		)
	}()

	if continuityNegotiated && h.cfg.ContinuityStore != nil {
		if summaries, sumErr := h.BuildUnresolvedIntentSummaries(connCtx, snap.UserID); sumErr == nil {
			readyUnresolvedIntents = summaries
		}
	}
	if proactiveNegotiated && proactiveSched != nil {
		if proj, ok := proactiveSched.BuildReadyProjection(connCtx); ok {
			readyProactiveProj = &proj
		}
	}
	ready, err := rec.Session.HandleHello(connCtx, helloMsg)
	if err != nil {
		closeWithReason(rec.Session.Epoch(), DiagStageWSHelloValidate, voiceproto.ErrCodeInvalidMessage, "failed to process session.hello", websocket.CloseProtocolError, CloseReasonProtocolError)
		return
	}
	connEpoch.Store(ready.Epoch)
	h.bindDebugCapture(rec.Session, debugDeps, hasDebugDeps, snap.UserID)
	// Record this connection as the session's latest before session.ready is
	// written: once the client sees ready it may immediately reconnect, and
	// that successor must observe this connection as its prior_conn_ref.
	priorConnRef := rec.SwapConnRef(diag.ConnRef())
	diag.SetSession(rec.SessionID, priorConnRef)
	flushReplyAcks(rec)
	if err := flushOutbound(rec); err != nil {
		wsCode, reason, side := classifyReadClose(err)
		diag.RecordClose(DiagStageWSReadySent, wsCode, reason, side, false, false)
		return
	}
	diag.LogReady(ready.Epoch, helloMsg.SessionID != "")
	if _, recErr := h.ReconcileOwnerIntents(connCtx, snap, rec.Session); recErr != nil {
		h.logger().Warn("voice reconnect intent reconciliation failed",
			"session_id", rec.SessionID,
			"user_id", snap.UserID,
			"error", recErr,
		)
	}
	if err := flushOutbound(rec); err != nil {
		wsCode, reason, side := classifyReadClose(err)
		diag.RecordClose(DiagStageWSReadySent, wsCode, reason, side, false, false)
		return
	}

	deliverResolvedReply := func(resolved ResolvedReply, trigger DeliveryTrigger) {
		if resolved.Incoming.SenderAgentID == "" {
			resolved.Incoming.SenderAgentID = resolved.SenderAgentID
		}
		rec.TrackReplyMeta(resolved.Incoming.MessageID, resolved.ReplyID, resolved.SenderAgentID)
		rec.TrackReplyLink(resolved.Incoming.MessageID, resolved.Incoming.ReplyToMessageID)
		replyRef := rec.EnsureReplyRef(resolved.Incoming.MessageID)
		linkedTurnRef := rec.LinkedTurnRefForReply(resolved.Incoming.MessageID)
		diag.SetReplyTrigger(resolved.Incoming.MessageID, trigger)
		diag.LogReplyStage("voice.handler", DiagStageReplyResolved, DiagOutcomeOK, trigger, replyRef, linkedTurnRef, "")
		if _, err := rec.Session.AdmitDelayedReply(resolved.Incoming); err != nil {
			return
		}
		_ = flushOutbound(rec)
	}

	h.logger().Info("voice session ready",
		"session_id", rec.SessionID,
		"user_id", snap.UserID,
		"client_kind", string(helloMsg.ClientKind),
		"epoch", ready.Epoch,
	)

	if hasDebugDeps {
		monitorWG.Add(1)
		go func() {
			defer monitorWG.Done()
			h.runDebugStateEmitter(connCtx, rec.Session, debugDeps, snap.UserID, ready.Epoch)
		}()
	}

	// Step 2: Start keepalive (PongWait read deadline + PingInterval pings).
	if err := wsprotocol.StartKeepalive(connCtx, conn, &writeMu, wsprotocol.ConnectionConfig{
		PingInterval: h.cfg.PingInterval,
		PongWait:     h.cfg.PongWait,
		WriteWait:    h.cfg.WriteWait,
	}); err != nil {
		return
	}

	// Step 2b: Bounded worker for committed utterance turns so the main read
	// loop remains responsive to cancellation, presence updates, and close.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		execGate := func(ctx context.Context, t *voiceproto.CommittedTurn) error {
			if res := h.recheckStanding(ctx, snap); res != StandingAllowed {
				closeForStanding(t.Epoch, DiagStageWSClosed, res)
				return errTurnStandingDenied
			}
			if rec.Session.Epoch() != t.Epoch {
				return errTurnEpochChanged
			}
			// Layer 2 pre-turn DB version check: catch cross-Hub mutations even
			// if a LISTEN/NOTIFY wake was missed during a reconnect gap.
			if memoryNegotiated && hasMemDeps && memDeps.MemoryStore() != nil {
				if st, err := memDeps.MemoryStore().GetVoiceMemoryVersion(ctx, snap.UserID); err == nil {
					curSnap := rec.Session.MemorySnapshot()
					if st.MemoryVersion != rec.Session.MemoryVersion() ||
						(st.Paused && curSnap.State != memory.StatePaused) ||
						curSnap.State == memory.StateDegradedSlow ||
						curSnap.State == memory.StateUnavailable {
						newSnap := HydrateVoiceMemory(ctx, memDeps, rec.CurrentAuthSnapshot(), "", h.cfg.MemoryConfig, h.cfg.Clock())
						rec.Session.ApplyMemorySnapshot(newSnap, true)
					}
				}
			}
			return nil
		}
		onResult := func(t *voiceproto.CommittedTurn, err error) {
			// A turn cut short by connection teardown is not a proven non-send;
			// leave its intent for deadline reconciliation.
			if err == nil || connCtx.Err() == nil {
				h.settleNonDispatchedTurn(connCtx, rec, snap, t.RequestID)
			}
			if err != nil {
				var stageErr *voiceproto.ProviderStageError
				if errors.As(err, &stageErr) {
					h.logProviderStageError(rec.SessionID, snap.UserID, rec.Session.Epoch(), stageErr)
				}
			}
			_ = flushOutbound(rec)
		}
		ready := rec.Session.TurnReady()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-handle.supersedeCh:
				return
			case <-ready:
				// Signals coalesce: drain until the queue is empty.
				epoch := connEpoch.Load()
				if !rec.Session.RunQueuedTurnsIfEpoch(connCtx, epoch, execGate, onResult) && rec.Session.Epoch() != epoch {
					return
				}
			}
		}
	}()

	// Step 2c: Asynchronous initial catch-up of any already-pending replies
	// (deduped by MessageID) so the main read loop starts immediately after
	// session.ready and never buffers paced client frames behind synthesis.
	//
	// Strict reconnect boundary:
	//   - CreatedAt < reconnectCutoffAt  -> backlog batch (DeliverInitialBacklog)
	//   - CreatedAt >= reconnectCutoffAt -> fresh live arrivals (DeliverDelayedReply)
	// When a mixed initial list contains both fresh and backlog rows, all fresh
	// items are registered FIRST so fresh arrivals always win over backlog.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		initialReplies, listErr := h.deps.ListPendingReplies(connCtx, snap)
		if listErr != nil || connCtx.Err() != nil {
			return
		}
		var replayOfferedSet map[string]struct{}
		if h.cfg.ContinuityStore != nil {
			if offeredIDs, roErr := h.cfg.ContinuityStore.ListReplayOfferedReplyIDs(connCtx, snap.UserID); roErr == nil && len(offeredIDs) > 0 {
				replayOfferedSet = make(map[string]struct{}, len(offeredIDs))
				for _, rid := range offeredIDs {
					replayOfferedSet[rid] = struct{}{}
				}
			}
		}
		diag.LogCatchupLoaded(len(initialReplies))
		var freshBatch []ResolvedReply
		var backlogBatch []ResolvedReply
		for _, r := range initialReplies {
			if r.Incoming.SenderAgentID == "" {
				r.Incoming.SenderAgentID = r.SenderAgentID
			}
			if _, offered := replayOfferedSet[r.ReplyID]; offered {
				r.Incoming.ReplayOffered = true
				r.Incoming.PriorAttempt = true
			}
			rec.TrackReplyMeta(r.Incoming.MessageID, r.ReplyID, r.SenderAgentID)
			if r.Incoming.CreatedAt.Before(reconnectCutoffAt) {
				backlogBatch = append(backlogBatch, r)
			} else {
				freshBatch = append(freshBatch, r)
			}
		}
		for _, r := range freshBatch {
			if connCtx.Err() != nil {
				return
			}
			deliverResolvedReply(r, DeliveryTriggerCatchup)
		}
		if len(backlogBatch) == 0 || connCtx.Err() != nil {
			return
		}
		if rec.Session.CatchupRecapNegotiated() {
			incoming := make([]voiceproto.IncomingReply, 0, len(backlogBatch))
			for _, r := range backlogBatch {
				incoming = append(incoming, r.Incoming)
			}
			if err := rec.Session.DeliverInitialBacklog(connCtx, incoming); err == nil {
				_ = flushOutbound(rec)
			}
			return
		}
		for _, r := range backlogBatch {
			if connCtx.Err() != nil {
				return
			}
			deliverResolvedReply(r, DeliveryTriggerCatchup)
		}
	}()

	// Step 2d: Bounded single-slot worker for explicit card.action("selected")
	// playback attempts so provider synthesis never blocks the WS read loop.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		execGate := func(ctx context.Context, p *voiceproto.PendingCardPlay) error {
			playReplyRef := rec.EnsureReplyRef(p.MessageID)
			playLinkedTurnRef := rec.LinkedTurnRefForReply(p.MessageID)
			if res := h.recheckStanding(ctx, snap); res != StandingAllowed {
				playRef, _ := diag.EndPlay(p.MessageID)
				diag.LogReplyStage("voice.handler", DiagStageReplyPlayEligibility, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
					"play_refusal_reason", string(PlayRefusalStandingDenied),
				)
				diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
					"play_refusal_reason", string(PlayRefusalStandingDenied),
					"reply_ack", string(ReplyAckOutcomeUnknown),
				)
				closeForStanding(p.Epoch, DiagStageWSClosed, res)
				return errTurnStandingDenied
			}
			if rec.Session.Epoch() != p.Epoch {
				playRef, _ := diag.EndPlay(p.MessageID)
				diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeSuperseded, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
					"reply_ack", string(ReplyAckOutcomeUnknown),
				)
				return errTurnEpochChanged
			}
			if _, senderAgentID, ok := rec.ReplyMeta(p.MessageID); ok && senderAgentID != "" {
				if !h.deps.CheckReplyAccess(ctx, snap, senderAgentID) {
					playRef, _ := diag.EndPlay(p.MessageID)
					diag.LogReplyStage("voice.handler", DiagStageReplyPlayEligibility, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
						"play_refusal_reason", string(PlayRefusalStandingDenied),
					)
					diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
						"play_refusal_reason", string(PlayRefusalStandingDenied),
						"reply_ack", string(ReplyAckOutcomeUnknown),
					)
					_ = writeRecoverableError(rec, h.cardPlayError(rec, p.Epoch, voiceproto.ErrCodeForbidden, voiceproto.ErrorStageCardPlayForbidden, "access to replying agent has been revoked", p.MessageID, p.AttemptID), playReplyRef)
					return errCardPlayForbidden
				}
			}
			return nil
		}
		onResult := func(p *voiceproto.PendingCardPlay, _ error) {
			flushReplyAcks(rec)
			flushErr := flushOutbound(rec)
			if p != nil {
				playRef, termLogged := diag.EndPlay(p.MessageID)
				if playRef != "" && !termLogged {
					playReplyRef := rec.EnsureReplyRef(p.MessageID)
					playLinkedTurnRef := rec.LinkedTurnRefForReply(p.MessageID)
					diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeDisconnected, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
						"reply_ack", string(ReplyAckOutcomeUnknown),
					)
				}
			}
			if flushErr != nil && !closedByServer.Load() {
				wsCode, reason, side := classifyReadClose(flushErr)
				diag.RecordClose(DiagStageWSClosed, wsCode, reason, side, false, false)
			}
		}
		cardReady := rec.Session.CardPlayReady()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-cardReady:
				rec.Session.RunPendingCardPlay(connCtx, execGate, onResult)
			}
		}
	}()

	// Step 2e: Bounded single-slot worker for automatic delayed-reply synthesis
	// and playback so stalled synthesis never blocks the monitor goroutine or
	// delays subsequent visible reply.cards.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		execGate := func(ctx context.Context, p *voiceproto.PendingReplyPlay) error {
			if rec.Session.Epoch() != p.Epoch {
				return errTurnEpochChanged
			}
			curSnap := rec.CurrentAuthSnapshot()
			if res := h.recheckStanding(ctx, curSnap); res != StandingAllowed {
				if rec.Session.Epoch() != p.Epoch {
					return errTurnEpochChanged
				}
				closeForStanding(p.Epoch, DiagStageWSClosed, res)
				return errTurnStandingDenied
			}
			if rec.Session.Epoch() != p.Epoch {
				return errTurnEpochChanged
			}
			if _, senderAgentID, ok := rec.ReplyMeta(p.MessageID); ok && senderAgentID != "" {
				if !h.deps.CheckReplyAccess(ctx, curSnap, senderAgentID) {
					return errCardPlayForbidden
				}
			}
			return nil
		}
		onResult := func(p *voiceproto.PendingReplyPlay, _ error) {
			if p != nil && rec.Session.Epoch() != p.Epoch {
				return
			}
			select {
			case <-handle.supersedeCh:
				return
			case <-connCtx.Done():
				return
			default:
			}
			flushReplyAcks(rec)
			if flushErr := flushOutbound(rec); flushErr != nil && !closedByServer.Load() {
				wsCode, reason, side := classifyReadClose(flushErr)
				diag.RecordClose(DiagStageWSClosed, wsCode, reason, side, false, false)
			}
		}
		replyReady := rec.Session.ReplyPlayReady()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-handle.supersedeCh:
				return
			case <-replyReady:
				rec.Session.RunPendingReplyPlay(connCtx, execGate, onResult)
			}
		}
	}()

	// Step 3: Background monitor for periodic standing rechecks, delayed-reply
	// wake pushes, idle timeout, and same-user reconnect supersession.
	idlePoll := h.cfg.IdleTimeout / 4
	if idlePoll > time.Second {
		idlePoll = time.Second
	}
	if idlePoll < 20*time.Millisecond {
		idlePoll = 20 * time.Millisecond
	}

	monitorWG.Add(1)
	go func() {
		defer monitorWG.Done()
		recheckTicker := time.NewTicker(h.cfg.RecheckInterval)
		defer recheckTicker.Stop()
		idleTicker := time.NewTicker(idlePoll)
		defer idleTicker.Stop()
		var leaseRenewCh <-chan time.Time
		if leaseCtrl != nil && leaseCtrl.Enabled() {
			leaseRenewTicker := time.NewTicker(h.cfg.PlaybackLeaseRenewInterval)
			defer leaseRenewTicker.Stop()
			leaseRenewCh = leaseRenewTicker.C
		}
		var proactivePollCh <-chan time.Time
		if proactiveSched != nil {
			pollInterval := h.cfg.ProactivePollInterval
			if pollInterval <= 0 {
				pollInterval = DefaultProactivePollInterval
			}
			proactivePollTicker := time.NewTicker(pollInterval)
			defer proactivePollTicker.Stop()
			proactivePollCh = proactivePollTicker.C
		}

		for {
			select {
			case <-connCtx.Done():
				diag.RecordClose(DiagStageWSClosed, websocket.CloseGoingAway, CloseReasonServerShutdown, InitiatingSideServer, true, false)
				closedByServer.Store(true)
				_ = conn.Close()
				return
			case hint, ok := <-continuityHintCh:
				if !ok {
					continuityHintCh = nil
					continue
				}
				if hint.Kind == "lease_changed" && leaseCtrl != nil && leaseCtrl.MarkHintReceived(hint.Generation) {
					ok, lostNow, gen, reason := leaseCtrl.VerifyForSynthesis(connCtx)
					if !ok && lostNow {
						leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
						rec.Session.InterruptActivePlayback("playback_lease_lost")
						if proactiveSched != nil {
							proactiveSched.InterruptActive(connCtx, "playback_lease_lost")
						}
						emitLeaseStatus(rec, false, gen, reason)
						_ = flushOutbound(rec)
					}
				}
			case wake, ok := <-proactiveWakeCh:
				if !ok {
					proactiveWakeCh = nil
					continue
				}
				if checkAutoPlayback != nil && (wake.Kind == "prefs_changed" || wake.Kind == "device_changed") {
					if ok, reason := checkAutoPlayback(connCtx); !ok {
						if rec.Session.InterruptActiveAutomaticPlayback(reason) {
							if leaseCtrl != nil && leaseCtrl.Enabled() {
								leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							}
							_ = flushOutbound(rec)
						}
					}
				}
				if proactiveSched != nil {
					proactiveSched.HandleWake(connCtx, wake)
					_ = flushOutbound(rec)
					if wake.Kind == "update_changed" && wake.Action == "play_refused" {
						// Display-only refusal hint for the requesting UI; never
						// triggers automatic speech.
					} else if wake.Kind == "update_changed" && wake.Action == "play" {
						if proactiveSched.HasPendingManualPlay() {
							workerWG.Add(1)
							go func() {
								defer workerWG.Done()
								proactiveSched.PlayPendingManual(connCtx)
								_ = flushOutbound(rec)
							}()
						}
					} else if !proactiveSched.IsBusy() {
						workerWG.Add(1)
						go func() {
							defer workerWG.Done()
							if proactiveSched.EvaluateAndSpeak(connCtx) {
								_ = flushOutbound(rec)
							}
						}()
					}
				}
			case <-proactivePollCh:
				if checkAutoPlayback != nil && rec.Session.HasActiveAutomaticPlayback() {
					if ok, reason := checkAutoPlayback(connCtx); !ok {
						if rec.Session.InterruptActiveAutomaticPlayback(reason) {
							if leaseCtrl != nil && leaseCtrl.Enabled() {
								leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							}
							_ = flushOutbound(rec)
						}
					}
				}
				if proactiveSched != nil {
					proactiveSched.FlushAcks(connCtx)
					if !proactiveSched.IsBusy() {
						workerWG.Add(1)
						go func() {
							defer workerWG.Done()
							if proactiveSched.EvaluateAndSpeak(connCtx) {
								_ = flushOutbound(rec)
							}
						}()
					}
				}
			case <-leaseRenewCh:
				if checkAutoPlayback != nil && rec.Session.HasActiveAutomaticPlayback() {
					if ok, reason := checkAutoPlayback(connCtx); !ok {
						if rec.Session.InterruptActiveAutomaticPlayback(reason) {
							if leaseCtrl != nil && leaseCtrl.Enabled() {
								leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							}
							_ = flushOutbound(rec)
						}
					}
				}
				if proactiveSched != nil {
					proactiveSched.TouchHeartbeat(connCtx)
				}
				if leaseCtrl != nil {
					if owner, _, _ := leaseCtrl.Status(); owner {
						if lost, gen, reason := leaseCtrl.Renew(connCtx); lost {
							leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							rec.Session.InterruptActivePlayback("playback_lease_lost")
							if proactiveSched != nil {
								proactiveSched.InterruptActive(connCtx, "playback_lease_lost")
							}
							emitLeaseStatus(rec, false, gen, reason)
							_ = flushOutbound(rec)
						}
					} else if acquired, gen := leaseCtrl.TryPassiveReclaim(connCtx); acquired {
						if proactiveSched != nil {
							proactiveSched.AbandonStaleAttempts(connCtx, gen)
						}
						emitLeaseStatus(rec, true, gen, "claimed")
					}
				}
			case <-handle.supersedeCh:
				diag.RecordClose(DiagStageWSClosed, websocket.CloseNormalClosure, CloseReasonSuperseded, InitiatingSideServer, true, false)
				_ = writeText(voiceproto.SessionCloseMessage{
					V:      voiceproto.ProtocolVersion,
					Type:   voiceproto.TypeSessionClose,
					Epoch:  rec.Session.Epoch(),
					Code:   voiceproto.CloseCodeSuperseded,
					Reason: "superseded by a newer connection",
				})
				sendClose(websocket.CloseNormalClosure, string(voiceproto.CloseCodeSuperseded))
				return
			case <-handle.closeCh:
				sig := handle.closeReason()
				evictOnExit.Store(true)
				wsCode := sig.wsCode
				if wsCode == 0 {
					wsCode = websocket.CloseGoingAway
				}
				errCode := voiceproto.ErrorCode(sig.errCode)
				if errCode == "" {
					errCode = voiceproto.ErrCodeProviderError
				}
				errMsg := sig.errMsg
				if errMsg == "" {
					errMsg = "voice session closed due to hub configuration change"
				}
				reason := CloseReasonConfigChanged
				switch errCode {
				case voiceproto.ErrCodeExperimentDisabled:
					reason = CloseReasonExperimentDisabled
				case voiceproto.ErrorCode("server_shutdown"):
					reason = CloseReasonServerShutdown
				}
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, errCode, errMsg, wsCode, reason)
				cancelConn()
				return
			case wake, ok := <-replyWakeCh:
				if !ok {
					replyWakeCh = nil
					continue
				}
				wakeReplyRef := rec.EnsureReplyRef(wake.MessageID)
				diag.LogReplyWakeReceived(wakeReplyRef)
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				if resolved, allowed, err := h.deps.ResolvePendingReply(connCtx, snap, wake.ReplyID); err == nil && allowed && resolved != nil {
					deliverResolvedReply(*resolved, DeliveryTriggerLiveWake)
				}
			case memWake, ok := <-memWakeCh:
				if !ok {
					memWakeCh = nil
					continue
				}
				if memoryNegotiated && hasMemDeps {
					newSnap := HydrateVoiceMemory(connCtx, memDeps, rec.CurrentAuthSnapshot(), "", h.cfg.MemoryConfig, h.cfg.Clock())
					rec.Session.InvalidateMemory(memWake.MemoryVersion, mapMemoryInvalidatedReason(memWake.Reason), nil, newSnap)
					_ = flushOutbound(rec)
				}
			case stateEvt, ok := <-replyStateCh:
				if !ok {
					replyStateCh = nil
					continue
				}
				if res := h.recheckStanding(connCtx, rec.CurrentAuthSnapshot()); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				rec.Session.ApplyExternalReplyStateChange(connCtx, voiceproto.ExternalReplyStateChange{
					Revision:                stateEvt.Revision,
					Kind:                    stateEvt.Kind,
					DismissedMessageIDs:     stateEvt.DismissedMessageIDs,
					CompletedMessageIDs:     stateEvt.CompletedMessageIDs,
					ClearedPlayedMessageIDs: stateEvt.ClearedPlayedMessageIDs,
				})
				_ = flushOutbound(rec)
			case <-recheckTicker.C:
				curSnap := rec.CurrentAuthSnapshot()
				if res := h.recheckStanding(connCtx, curSnap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				for _, sid := range rec.Session.ActiveRecapSenderAgentIDs() {
					if !h.deps.CheckReplyAccess(connCtx, curSnap, sid) {
						rec.Session.InterruptRecapOnAccessLoss(sid)
						_ = flushOutbound(rec)
					}
				}
				revalidateRecallPlayback(rec, 0)
			case <-idleTicker.C:
				if rec.Session.SweepExpiredDrafts() > 0 {
					_ = flushOutbound(rec)
				}
				if scope, reason, settled := rec.Session.SweepStalePlaybackIfEpochWithScope(connEpoch.Load()); settled {
					h.logger().Warn("voice session playback watchdog settled stale playback",
						"session_id", rec.SessionID,
						"user_id", snap.UserID,
						"client_kind", string(helloMsg.ClientKind),
						"epoch", scope.Epoch,
						"reason", reason,
					)
					if leaseCtrl != nil && leaseCtrl.Enabled() {
						leaseCtrl.FinishAttemptForPlayback(connCtx, scope.PlaybackID, scope.Generation, store.VoicePlaybackAttemptInterrupted)
					}
					_ = flushOutbound(rec)
					if proactiveSched != nil {
						proactiveSched.FlushAcks(connCtx)
					}
					flushReplyAcks(rec)
				}
				if outcome := rec.Session.CheckIdleTimeoutOutcome(); outcome.TimedOut {
					closeReason := string(voiceproto.CloseCodeIdleTimeout)
					diagReason := CloseReasonIdleTimeout
					if outcome.InterruptedInFlightTurn {
						closeReason = voiceproto.CloseReasonIdleTimeoutInFlightTurn
						diagReason = CloseReasonIdleTimeoutInFlightTurn
						h.logger().Warn("voice session idle timeout interrupted in-flight turn",
							"session_id", rec.SessionID,
							"user_id", snap.UserID,
							"client_kind", string(helloMsg.ClientKind),
							"epoch", rec.Session.Epoch(),
							"interrupted_in_flight_turn", true,
						)
					}
					diag.RecordClose(DiagStageWSClosed, websocket.CloseNormalClosure, diagReason, InitiatingSideServer, true, false)
					_ = flushOutbound(rec)
					sendClose(websocket.CloseNormalClosure, closeReason)
					return
				}
			}
		}
	}()

	// Step 4: Main frame/control read loop.
	inputLimiter := newTokenBucket(h.cfg.MaxInputFramesPerSecond, h.cfg.MaxInputFramesBurst, h.cfg.Clock())
	controlLimiter := newTokenBucket(h.cfg.MaxControlMessagesPerSecond, h.cfg.MaxControlMessagesBurst, h.cfg.Clock())
	utterance := newUtteranceTracker(h.cfg.MaxUtteranceDuration, h.cfg.MaxUtteranceBytes)

	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				diag.RecordClose(DiagStageWSClosed, websocket.CloseMessageTooBig, CloseReasonMessageTooBig, InitiatingSideServer, true, false)
				sendClose(websocket.CloseMessageTooBig, "message_too_big")
			} else if !closedByServer.Load() {
				wsCode, reason, side := classifyReadClose(err)
				diag.RecordClose(DiagStageWSClosed, wsCode, reason, side, false, false)
			}
			return
		}

		now := h.cfg.Clock()
		switch mt {
		case websocket.BinaryMessage:
			if !inputLimiter.Allow(now) {
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodePolicyViolation, "input audio frame rate limit exceeded", websocket.ClosePolicyViolation, CloseReasonInputRateLimit)
				return
			}
			frame, err := voiceproto.DecodeAudioFrame(data)
			if err != nil {
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "invalid binary audio frame", websocket.CloseProtocolError, CloseReasonProtocolError)
				return
			}
			if err := utterance.Add(now, int64(len(frame.Payload))); err != nil {
				reason := CloseReasonSizeLimit
				if errors.Is(err, errUtteranceDurationExceeded) {
					reason = CloseReasonDurationLimit
				}
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodePolicyViolation, err.Error(), websocket.ClosePolicyViolation, reason)
				return
			}
			if err := rec.Session.HandleInputFrame(frame); err != nil {
				_ = flushOutbound(rec)
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "invalid input audio frame state", websocket.CloseProtocolError, CloseReasonProtocolError)
				return
			}
			if err := flushOutbound(rec); err != nil {
				if !closedByServer.Load() {
					wsCode, reason, side := classifyReadClose(err)
					diag.RecordClose(DiagStageWSClosed, wsCode, reason, side, false, false)
				}
				return
			}

		case websocket.TextMessage:
			if !controlLimiter.Allow(now) {
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodePolicyViolation, "control message rate limit exceeded", websocket.ClosePolicyViolation, CloseReasonControlRateLimit)
				return
			}
			msg, err := voiceproto.UnmarshalMessage(data)
			if err != nil {
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "invalid control message", websocket.CloseProtocolError, CloseReasonProtocolError)
				return
			}

			switch m := msg.(type) {
			case voiceproto.InputStartMessage:
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				if leaseCtrl != nil && leaseCtrl.Enabled() {
					if owner, _, _ := leaseCtrl.Status(); !owner {
						if acquired, gen, err := leaseCtrl.Claim(connCtx, true); err == nil && acquired {
							emitLeaseStatus(rec, true, gen, "claimed")
						}
					}
				}
				utterance.Start(now)
				prompt := ""
				if h.isSimulatorMode() {
					prompt = DefaultSimPrompt
				}
				reqID := uuid.NewString()
				turnRef := newTurnRef()
				rec.TrackTurnRef(reqID, turnRef)
				if err := rec.Session.HandleInputStart(m, reqID, prompt); err != nil {
					_ = flushOutbound(rec)
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "failed to start input", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				if proactiveSched != nil {
					proactiveSched.FlushAcks(connCtx)
				}
				diag.LogTurnAdmittedLinked(turnRef, rec.TakeClarifyOrigin())

			case voiceproto.InputEndMessage:
				if m.Disposition == voiceproto.InputDispositionCommit {
					if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
						closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
						return
					}
					matchesActive := rec.Session.MatchesActiveInput(m.UtteranceID, m.StreamID)
					var persistedReqID string
					if matchesActive {
						if err := utterance.CheckDuration(now); err != nil {
							utterance.Reset()
							closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodePolicyViolation, err.Error(), websocket.ClosePolicyViolation, CloseReasonDurationLimit)
							return
						}
						utterance.Reset()
						if m.Epoch == rec.Session.Epoch() {
							reqID := rec.Session.ActiveInputRequestID()
							committedIntent, intentPersisted, err := h.persistCommitIntent(connCtx, rec, snap, reqID, m.UtteranceID)
							if err != nil {
								rec.Session.DiscardActiveInput()
								h.logger().Warn("voice pre-dispatch intent commit failed; refusing send",
									"session_id", rec.SessionID,
									"user_id", snap.UserID,
									"request_id", reqID,
									"error", err,
								)
								errCode := voiceproto.ErrCodeProviderError
								errStage := voiceproto.ErrorStageDispatch
								if continuityNegotiated {
									errCode = voiceproto.ErrCodeStorageUnavailable
									errStage = voiceproto.ErrorStageCommit
								}
								_ = writeText(h.turnError(rec, rec.Session.Epoch(), errCode, errStage, "voice continuity storage is temporarily unavailable", reqID, m.UtteranceID))
								continue
							}
							if intentPersisted {
								persistedReqID = reqID
								if continuityNegotiated {
									_ = writeText(voiceproto.TurnCommittedMessage{
										V:           voiceproto.ProtocolVersion,
										Type:        voiceproto.TypeTurnCommitted,
										Epoch:       rec.Session.Epoch(),
										RequestID:   reqID,
										UtteranceID: m.UtteranceID,
										Stage:       string(committedIntent.Stage),
										CreatedAt:   committedIntent.CreatedAt.UTC().Format(time.RFC3339),
									})
								}
							}
						}
					}
					res, err := rec.Session.AdmitCommit(connCtx, m)
					if persistedReqID != "" && (err != nil || res.Outcome != voiceproto.AdmitAdmitted) {
						reason := "commit_rejected"
						if err == nil && res.Outcome == voiceproto.AdmitRejectedBusy {
							reason = "turn_queue_busy"
						}
						h.settleCommittedIntentReason(connCtx, rec, snap, persistedReqID, reason)
					}
					switch {
					case voiceproto.IsUnmatchedInputEnd(err):
						h.logger().Warn("voice input.end commit unmatched",
							"session_id", rec.SessionID,
							"user_id", snap.UserID,
							"epoch", m.Epoch,
							"disposition", string(m.Disposition),
							"reason", string(m.Reason),
							"has_active_input", rec.Session.HasActiveInput(),
						)
						_ = flushOutbound(rec)
						_ = writeRecoverableError(rec, h.turnError(rec, m.Epoch, voiceproto.ErrCodeInvalidMessage, "", "voice input did not match an active recording", "", m.UtteranceID), "")
					case err != nil:
						_ = flushOutbound(rec)
					case res.Outcome == voiceproto.AdmitRejectedBusy:
						h.logProviderError(rec.SessionID, snap.UserID, rec.Session.Epoch(), voiceproto.ErrorStageTurnBusy, errTurnBusy)
						_ = writeRecoverableError(rec, h.turnError(rec, rec.Session.Epoch(), voiceproto.ErrCodeProviderError, voiceproto.ErrorStageTurnBusy, "voice turn already in progress", res.RequestID, res.UtteranceID), "")
					}
					continue
				}
				if err := rec.Session.HandleInputEnd(connCtx, m); err != nil {
					if voiceproto.IsUnmatchedInputEnd(err) {
						h.logger().Info("voice input.end discard unmatched",
							"session_id", rec.SessionID,
							"user_id", snap.UserID,
							"epoch", m.Epoch,
							"disposition", string(m.Disposition),
							"reason", string(m.Reason),
							"has_active_input", rec.Session.HasActiveInput(),
						)
					}
					if !rec.Session.HasActiveInput() {
						utterance.Reset()
					}
					_ = flushOutbound(rec)
					continue
				}
				utterance.Reset()

			case voiceproto.PlaybackAckMessage:
				// Re-authorize a playing recall answer at most once per
				// RecallPlaybackRevalidateInterval. Once a check is pending,
				// this ack still records its sequence, but its credit waits
				// for a completed affirmative result.
				if m.Status == voiceproto.PlaybackAckProgress {
					revalidateRecallPlayback(rec, h.cfg.RecallPlaybackRevalidateInterval)
				}
				if err := rec.Session.HandlePlaybackAck(connCtx, m); err == nil {
					if m.Status == voiceproto.PlaybackAckInterrupted && leaseCtrl != nil && leaseCtrl.Enabled() {
						leaseCtrl.FinishAttemptForPlayback(connCtx, m.PlaybackID, m.Generation, store.VoicePlaybackAttemptInterrupted)
					}
				}
				if proactiveSched != nil {
					proactiveSched.FlushAcks(connCtx)
				}
				flushReplyAcks(rec)

			case voiceproto.RecapPresentedMessage:
				if !extNegotiated || !rec.Session.RecapPresentAckNegotiated() {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "recap.presented requires recap_present_ack_v1 capability", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				_ = rec.Session.HandleRecapPresented(m)
				_ = flushOutbound(rec)

			case voiceproto.DebugPlaybackStatusMessage:
				if !rec.Session.DebugTranscriptNegotiated() {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "debug.playback.status requires debug_transcript_v1 capability", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				_ = rec.Session.HandleDebugPlaybackStatus(m)

			case voiceproto.PlaybackClaimMessage:
				if !continuityNegotiated {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "playback.claim requires continuity capability", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				if m.Epoch != rec.Session.Epoch() {
					_ = writeRecoverableError(rec, h.turnError(rec, rec.Session.Epoch(), voiceproto.ErrCodeStaleEpoch, "", "stale epoch on playback.claim", "", ""), "")
					continue
				}
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				if leaseCtrl == nil || !leaseCtrl.Enabled() {
					_ = writeRecoverableError(rec, h.turnError(rec, rec.Session.Epoch(), voiceproto.ErrCodeStorageUnavailable, "", "voice continuity storage is temporarily unavailable", "", ""), "")
					continue
				}
				switch m.Action {
				case voiceproto.PlaybackClaimActionClaim:
					acquired, gen, err := leaseCtrl.Claim(connCtx, true)
					if err != nil {
						_ = writeRecoverableError(rec, h.turnError(rec, rec.Session.Epoch(), voiceproto.ErrCodeStorageUnavailable, "", "voice continuity storage is temporarily unavailable", "", ""), "")
						continue
					}
					if acquired && proactiveSched != nil {
						proactiveSched.AbandonStaleAttempts(connCtx, gen)
					}
					emitLeaseStatus(rec, acquired, gen, "claimed")
				case voiceproto.PlaybackClaimActionRelease:
					gen, _ := leaseCtrl.Release(connCtx)
					leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
					rec.Session.InterruptActivePlayback("playback_lease_released")
					if proactiveSched != nil {
						proactiveSched.InterruptActive(connCtx, "playback_lease_released")
					}
					emitLeaseStatus(rec, false, gen, "released")
				}

			case voiceproto.CardActionMessage:
				var playRef, playReplyRef, playLinkedTurnRef string
				if m.Action == voiceproto.CardActionSelected {
					playRef = newPlayRef()
					playReplyRef = rec.EnsureReplyRef(m.MessageID)
					playLinkedTurnRef = rec.LinkedTurnRefForReply(m.MessageID)
					diag.LogReplyStage("voice.handler", DiagStageReplyPlayActionWritten, DiagOutcomeOK, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef)
				}
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					if m.Action == voiceproto.CardActionSelected {
						diag.LogReplyStage("voice.handler", DiagStageReplyPlayEligibility, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
							"play_refusal_reason", string(PlayRefusalStandingDenied),
						)
						diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
							"play_refusal_reason", string(PlayRefusalStandingDenied),
							"reply_ack", string(ReplyAckOutcomeUnknown),
						)
					}
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				if m.Action == voiceproto.CardActionAskUpdate {
					h.handleAskUpdateCardAction(connCtx, rec, connEpoch.Load(), m, &workerWG, &flushMu, writeText, writeBinary)
					continue
				}
				if m.Action == voiceproto.CardActionFocus || m.Action == voiceproto.CardActionClearFocus {
					h.handleFocusCardAction(connCtx, rec, connEpoch.Load(), m, &flushMu, writeText, writeBinary)
					continue
				}
				startedDiagPlay := false
				if m.Action == voiceproto.CardActionSelected {
					if leaseCtrl != nil && leaseCtrl.Enabled() {
						if owner, _, _ := leaseCtrl.Status(); !owner {
							if acquired, gen, err := leaseCtrl.Claim(connCtx, true); err == nil && acquired {
								emitLeaseStatus(rec, true, gen, "claimed")
							}
						}
					}
					if _, senderAgentID, ok := rec.ReplyMeta(m.MessageID); ok && senderAgentID != "" {
						if !h.deps.CheckReplyAccess(connCtx, rec.CurrentAuthSnapshot(), senderAgentID) {
							rec.Session.InterruptRecapOnAccessLoss(senderAgentID)
							_ = flushOutbound(rec)
							diag.LogReplyStage("voice.handler", DiagStageReplyPlayEligibility, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
								"play_refusal_reason", string(PlayRefusalStandingDenied),
							)
							diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
								"play_refusal_reason", string(PlayRefusalStandingDenied),
								"reply_ack", string(ReplyAckOutcomeUnknown),
							)
							_ = writeRecoverableError(rec, h.cardPlayError(rec, rec.Session.Epoch(), voiceproto.ErrCodeForbidden, voiceproto.ErrorStageCardPlayForbidden, "access to replying agent has been revoked", m.MessageID, m.AttemptID), playReplyRef)
							continue
						}
					}
					if !diag.HasActivePlay(m.MessageID) {
						diag.BeginPlay(m.MessageID, playRef)
						startedDiagPlay = true
					}
				}
				if m.Action == voiceproto.CardActionCancelMemory || m.Action == voiceproto.CardActionRetryMemory {
					if err := rec.Session.HandleMemoryCardAction(connCtx, m); err != nil {
						_ = writeText(voiceproto.SessionErrorMessage{
							V:           voiceproto.ProtocolVersion,
							Type:        voiceproto.TypeSessionError,
							Epoch:       rec.Session.Epoch(),
							Code:        voiceproto.ErrCodeInvalidMessage,
							Message:     err.Error(),
							Recoverable: true,
						})
					}
					_ = flushOutbound(rec)
					continue
				}
				admitted, err := rec.Session.AdmitCardAction(m)
				if err != nil {
					if startedDiagPlay {
						ref, termLogged := diag.EndPlay(m.MessageID)
						if ref != "" && !termLogged && connCtx.Err() != nil {
							diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeDisconnected, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, ref,
								"reply_ack", string(ReplyAckOutcomeUnknown),
							)
						}
					}
					flushMu.Lock()
					items, ok := rec.Session.DrainOutboundOrderedIfEpoch(connEpoch.Load())
					if !ok {
						flushMu.Unlock()
						return
					}
					hasErr := false
					for _, it := range items {
						var werr error
						if it.Frame != nil {
							werr = writeBinary(*it.Frame)
						} else {
							outMsg := it.Message
							if se, ok := outMsg.(voiceproto.SessionErrorMessage); ok {
								hasErr = true
								werr = writeRecoverableError(rec, se, playReplyRef)
							} else {
								werr = writeText(outMsg)
							}
						}
						if werr != nil {
							flushMu.Unlock()
							return
						}
					}
					flushMu.Unlock()
					if !hasErr {
						_ = writeRecoverableError(rec, h.cardPlayError(rec, rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, voiceproto.ErrorStageCardPlayUnavailable, "unknown or ineligible reply card", m.MessageID, m.AttemptID), playReplyRef)
					}
					continue
				}
				flushReplyAcks(rec)
				if m.Action == voiceproto.CardActionSelected {
					if !admitted {
						if startedDiagPlay {
							_, _ = diag.EndPlay(m.MessageID)
						}
						diag.LogReplyStage("voice.handler", DiagStageReplyPlayEligibility, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
							"play_refusal_reason", string(PlayRefusalActiveSynth),
						)
						diag.LogReplyStage("voice.handler", DiagStageReplyPlayTerminal, DiagOutcomeRefused, DeliveryTriggerManualPlay, playReplyRef, playLinkedTurnRef, playRef,
							"play_refusal_reason", string(PlayRefusalActiveSynth),
							"reply_ack", string(ReplyAckOutcomeUnknown),
						)
					}
					flushErr := flushOutbound(rec)
					if flushErr != nil {
						if !closedByServer.Load() {
							wsCode, reason, side := classifyReadClose(flushErr)
							diag.RecordClose(DiagStageWSClosed, wsCode, reason, side, false, false)
						}
						return
					}
					continue
				}

			case voiceproto.DraftActionMessage:
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				if !rec.Session.DraftNegotiated() {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "draft capability not negotiated", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				if err := rec.Session.HandleDraftAction(connCtx, m); err != nil {
					_ = flushOutbound(rec)
					if errors.Is(err, voiceproto.ErrDraftNotNegotiated) {
						closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "draft capability not negotiated", websocket.CloseProtocolError, CloseReasonProtocolError)
						return
					}
					continue
				}

			case voiceproto.ActivityUpdateMessage:
				if m.HasExtFields() && !extNegotiated {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "activity.update extension fields require scion.voice.v1.ext", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				activityErr := rec.Session.HandleActivityUpdate(connCtx, m)
				if proactiveSched != nil {
					proactiveSched.FlushAcks(connCtx)
				}
				if activityErr == nil && leaseCtrl != nil && leaseCtrl.Enabled() {
					hidden := m.Presence == voiceproto.PresenceBackground || (m.Visible != nil && !*m.Visible)
					if hidden {
						if gen, released := leaseCtrl.Release(connCtx); released {
							leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							rec.Session.InterruptActivePlayback("page_hidden")
							if proactiveSched != nil {
								proactiveSched.InterruptActive(connCtx, "page_hidden")
							}
							emitLeaseStatus(rec, false, gen, "released")
						}
					} else if m.Presence == voiceproto.PresenceActive {
						fg := rec.Session.ProactiveForegroundSnapshot()
						leaseCtrl.SetPassiveEligible(fg.Visible && fg.AudioReady)
					}
				}

			case voiceproto.AppReadinessMessage:
				if !extNegotiated || !rec.Session.AppReadinessNegotiated() {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "app.readiness not negotiated", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				if m.Seq > 0 && !rec.Session.AppReadinessAckNegotiated() {
					closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "app.readiness seq requires app_readiness_ack_v1", websocket.CloseProtocolError, CloseReasonProtocolError)
					return
				}
				if res := h.recheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), DiagStageWSClosed, res)
					return
				}
				readinessErr := rec.Session.HandleAppReadiness(m)
				if readinessErr == nil && leaseCtrl != nil && leaseCtrl.Enabled() {
					if m.Visible != nil && !*m.Visible {
						if gen, released := leaseCtrl.Release(connCtx); released {
							leaseCtrl.FinishActiveAttempt(connCtx, "", store.VoicePlaybackAttemptInterrupted)
							rec.Session.InterruptActivePlayback("page_hidden")
							if proactiveSched != nil {
								proactiveSched.InterruptActive(connCtx, "page_hidden")
							}
							emitLeaseStatus(rec, false, gen, "released")
						}
					} else if m.AudioReady != nil && !*m.AudioReady {
						leaseCtrl.SetPassiveEligible(false)
					}
				}
				if m.Seq > 0 && rec.Session.AppReadinessAckNegotiated() && readinessErr == nil {
					fg := rec.Session.ProactiveForegroundSnapshot()
					_ = writeText(voiceproto.AppReadinessAckMessage{
						V:     voiceproto.ProtocolVersion,
						Type:  voiceproto.TypeAppReadinessAck,
						Epoch: rec.Session.Epoch(),
						Seq:   m.Seq,
						Ready: fg.Visible && fg.AudioReady && !fg.LastReadiness.IsZero(),
					})
				}

			case voiceproto.SessionCancelMessage:
				if scope, settled, err := rec.Session.HandleSessionCancelWithScope(m); err == nil && settled {
					if leaseCtrl != nil && leaseCtrl.Enabled() {
						leaseCtrl.FinishAttemptForPlayback(connCtx, scope.PlaybackID, scope.Generation, store.VoicePlaybackAttemptInterrupted)
					}
				}
				if proactiveSched != nil {
					proactiveSched.FlushAcks(connCtx)
				}
				flushReplyAcks(rec)

			case voiceproto.SessionSilenceMessage:
				_ = rec.Session.HandleSilence(m)
				flushReplyAcks(rec)

			case voiceproto.SessionCloseMessage:
				_ = rec.Session.HandleClose(m)
				_ = flushOutbound(rec)
				cleanClose = true
				diag.RecordClose(DiagStageWSClosed, websocket.CloseNormalClosure, CloseReasonClientClose, InitiatingSideClient, false, true)
				sendClose(websocket.CloseNormalClosure, string(m.Code))
				return

			default:
				closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "unexpected control message type", websocket.CloseProtocolError, CloseReasonProtocolError)
				return
			}

			if err := flushOutbound(rec); err != nil {
				if !closedByServer.Load() {
					wsCode, reason, side := classifyReadClose(err)
					diag.RecordClose(DiagStageWSClosed, wsCode, reason, side, false, false)
				}
				return
			}

		default:
			closeWithReason(rec.Session.Epoch(), DiagStageWSClosed, voiceproto.ErrCodeInvalidMessage, "unsupported WebSocket frame type", websocket.CloseProtocolError, CloseReasonProtocolError)
			return
		}
	}
}

// turnError builds a turn-scoped session.error. utterance_id is included only
// when the session negotiated auto_turns, so strict legacy decoders never see
// the additive field.
func (h *Handler) turnError(rec *SessionRecord, epoch uint64, code voiceproto.ErrorCode, stage voiceproto.ErrorStage, message, requestID, utteranceID string) voiceproto.SessionErrorMessage {
	msg := voiceproto.SessionErrorMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeSessionError,
		Epoch:       epoch,
		Code:        code,
		Stage:       stage,
		Message:     message,
		Recoverable: true,
		RequestID:   requestID,
	}
	if rec.Session.AutoTurnsNegotiated() {
		msg.UtteranceID = utteranceID
	}
	return msg
}

// cardPlayError builds a card-scoped session.error. Additive play_retry_v1
// fields (stage, message_id, attempt_id) are included only when the session
// negotiated play_retry_v1 so strict legacy decoders never see unknown fields.
func (h *Handler) cardPlayError(rec *SessionRecord, epoch uint64, code voiceproto.ErrorCode, stage voiceproto.ErrorStage, message, messageID, attemptID string) voiceproto.SessionErrorMessage {
	msg := voiceproto.SessionErrorMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeSessionError,
		Epoch:       epoch,
		Code:        code,
		Message:     message,
		Recoverable: true,
	}
	if rec.Session.PlayRetryNegotiated() {
		msg.Stage = stage
		msg.MessageID = messageID
		msg.AttemptID = attemptID
	}
	return msg
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

func cueClockNow(clock func() time.Time) time.Time {
	if clock == nil {
		return time.Now()
	}
	return clock()
}
