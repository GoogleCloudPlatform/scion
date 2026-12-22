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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Handler serves GET /api/v1/voice/ws.
type Handler struct {
	deps     Deps
	cfg      Config
	registry *SessionRegistry
	upgrader websocket.Upgrader
}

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
		Subprotocols:    []string{SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1},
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
	return h.registry.CloseAndEvictAll(wsCode, errCode, errMsg)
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
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET is allowed on /api/v1/voice/ws")
		return
	}
	if !h.deps.ExperimentEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice mode is not enabled")
		return
	}
	if r.URL.RawQuery != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "query parameters are not permitted on /api/v1/voice/ws")
		return
	}
	if !h.deps.CheckOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "origin_forbidden", "cross-origin or invalid origin WebSocket upgrade rejected")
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
		writeJSONError(w, status, code, msg)
		return
	}

	if !websocket.IsWebSocketUpgrade(r) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "WebSocket upgrade required")
		return
	}
	if protos := websocket.Subprotocols(r); len(protos) > 0 && !slices.Contains(protos, SubprotocolV1) && !slices.Contains(protos, SubprotocolV1Feed) && !slices.Contains(protos, SubprotocolV1FeedTimeZone) && !slices.Contains(protos, SubprotocolV1Recall) {
		writeJSONError(w, http.StatusBadRequest, "unsupported_subprotocol", "Sec-WebSocket-Protocol must include scion.voice.v1")
		return
	}

	if err := h.registry.AcquireConn(admit.Snapshot.UserID); err != nil {
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "concurrent voice connection limit exceeded")
		return
	}
	defer h.registry.ReleaseConn(admit.Snapshot.UserID)

	conn, err := h.upgraderFor().Upgrade(w, r, nil)
	if err != nil {
		// Upgrader already wrote the HTTP error response.
		return
	}
	conn.SetReadLimit(h.cfg.MaxWSReadBytes)

	h.serveConn(r.Context(), conn, admit.Snapshot)
}

func (h *Handler) buildSession(
	ctx context.Context,
	snap AuthSnapshot,
	snapBox *authSnapshotBox,
	sessionID string,
	recallNegotiated bool,
	sessCfg voiceproto.SessionConfig,
) (*voiceproto.Session, func(), error) {
	if snapBox != nil {
		snapBox.Set(snap)
	}
	if h.cfg.SessionFactory != nil {
		sess := h.cfg.SessionFactory(sessionID, sessCfg)
		return sess, func() {
			if sess != nil {
				sess.Close()
			}
		}, nil
	}

	sel := h.effectiveProvider()
	switch sel.Mode {
	case ProviderModeSimulator:
		sess := NewDefaultSimSession(sessionID, sessCfg)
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
		adapter, err := gemini.NewAdapter(gemini.Config{
			EndpointURL:      geminiCfg.EndpointURL,
			Model:            geminiCfg.Model,
			VoiceName:        voiceName,
			ThinkingLevel:    geminiCfg.ThinkingLevel,
			CredentialLookup: geminiCfg.CredentialLookup,
			Directory:        dir,
			RecallEnabled:    recallNegotiated,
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
		getSnap := func() AuthSnapshot {
			if snapBox != nil {
				return snapBox.Get()
			}
			return snap
		}
		disp := newDelegateDispatcher(h.deps, getSnap, sessionID)
		sessCfg.Directory = dir
		sess := voiceproto.NewSession(prov, disp, sessCfg)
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
		adapter, err := openai.NewAdapter(openai.Config{
			EndpointURL:      openaiCfg.EndpointURL,
			Model:            openaiCfg.Model,
			VoiceName:        voiceName,
			CredentialLookup: openaiCfg.CredentialLookup,
			Directory:        dir,
			RecallEnabled:    recallNegotiated,
			RequireTLS:       !openaiCfg.AllowInsecureLoopbackWS,
			TurnTimeout:      openaiCfg.TurnTimeout,
		})
		if err != nil {
			return nil, nil, ErrProviderNotConfigured
		}
		prov := &rateLimitedProvider{
			inner:    adapter,
			registry: h.registry,
			userID:   snap.UserID,
		}
		getSnap := func() AuthSnapshot {
			if snapBox != nil {
				return snapBox.Get()
			}
			return snap
		}
		disp := newDelegateDispatcher(h.deps, getSnap, sessionID)
		sessCfg.Directory = dir
		sess := voiceproto.NewSession(prov, disp, sessCfg)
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

func (h *Handler) serveConn(reqCtx context.Context, conn *websocket.Conn, snap AuthSnapshot) {
	connCtx, cancelConn := context.WithCancel(reqCtx)
	defer cancelConn()

	var writeMu sync.Mutex
	var flushMu sync.Mutex
	var closeOnce sync.Once
	var closedByServer atomic.Bool
	var evictOnExit atomic.Bool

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

	closeWithError := func(epoch uint64, errCode voiceproto.ErrorCode, msg string, wsCode int) {
		if !closedByServer.Load() {
			_ = writeText(voiceproto.SessionErrorMessage{
				V:           voiceproto.ProtocolVersion,
				Type:        voiceproto.TypeSessionError,
				Epoch:       epoch,
				Code:        errCode,
				Message:     msg,
				Recoverable: false,
			})
		}
		sendClose(wsCode, string(errCode))
	}

	closeForStanding := func(epoch uint64, res StandingResult) {
		evictOnExit.Store(true)
		switch res {
		case StandingExperimentDisabled:
			closeWithError(epoch, voiceproto.ErrCodeExperimentDisabled, "voice mode disabled", WSCloseExperimentOff)
		case StandingForbidden:
			closeWithError(epoch, voiceproto.ErrCodeForbidden, "account access revoked", WSCloseForbidden)
		case StandingTokenExpired:
			closeWithError(epoch, voiceproto.ErrCodeUnauthorized, "session token expired", WSCloseUnauthorized)
		case StandingRevoked:
			closeWithError(epoch, voiceproto.ErrCodeUnauthorized, "session revoked", WSCloseUnauthorized)
		default:
			closeWithError(epoch, voiceproto.ErrCodeUnauthorized, "standing verification failed", WSCloseUnauthorized)
		}
		cancelConn()
	}

	flushReplyAcks := func(rec *SessionRecord) {
		for _, ack := range rec.Session.DrainReplyAcks() {
			if replyID, _, ok := rec.ReplyMeta(ack.MessageID); ok && replyID != "" {
				_ = h.deps.AckPendingReply(connCtx, snap, replyID, "acknowledged", string(ack.Action))
			}
		}
	}

	flushOutbound := func(rec *SessionRecord) error {
		flushMu.Lock()
		defer flushMu.Unlock()
		// Write in emitted order so a cue's binary frames are never reordered
		// past a following playback.start. Frames are still dropped while the
		// user is speaking (barge-in).
		for _, it := range rec.Session.DrainOutboundOrdered() {
			if it.Frame != nil {
				if rec.Session.HasActiveInput() {
					continue
				}
				if err := writeBinary(*it.Frame); err != nil {
					return err
				}
				continue
			}
			m := it.Message
			if err := writeText(m); err != nil {
				return err
			}
			// Mark presented strictly after a successful card write. Presented
			// rows remain recoverable in ListDelegatePendingReplies until
			// explicit terminal ack (completed playback or explicit dismissal).
			if card, ok := m.(voiceproto.ReplyCardMessage); ok {
				if replyID, _, has := rec.ReplyMeta(card.MessageID); has && replyID != "" {
					_ = h.deps.AckPendingReply(connCtx, snap, replyID, "presented", "card_written")
				}
			}
		}
		return nil
	}

	// Step 1: First message MUST be session.hello within HelloTimeout.
	_ = conn.SetReadDeadline(time.Now().Add(h.cfg.HelloTimeout))
	msgType, rawHello, err := conn.ReadMessage()
	if err != nil {
		if errors.Is(err, websocket.ErrReadLimit) {
			sendClose(websocket.CloseMessageTooBig, "message_too_big")
			return
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			sendClose(websocket.CloseNormalClosure, "hello_timeout")
			return
		}
		_ = conn.Close()
		return
	}
	if msgType != websocket.TextMessage {
		closeWithError(0, voiceproto.ErrCodeInvalidMessage, "first message must be session.hello text frame", websocket.CloseProtocolError)
		return
	}
	decodedHello, err := voiceproto.UnmarshalMessage(rawHello)
	if err != nil {
		closeWithError(0, voiceproto.ErrCodeInvalidMessage, "invalid session.hello message", websocket.CloseProtocolError)
		return
	}
	helloMsg, ok := decodedHello.(voiceproto.SessionHelloMessage)
	if !ok {
		closeWithError(0, voiceproto.ErrCodeInvalidMessage, "first message must be session.hello", websocket.CloseProtocolError)
		return
	}

	// Synchronous standing + experiment recheck before session.hello.
	if res := h.deps.RecheckStanding(connCtx, snap); res != StandingAllowed {
		closeForStanding(0, res)
		return
	}

	recallNegotiated := conn.Subprotocol() == SubprotocolV1Recall && h.recallGrantable()
	timeZoneNegotiated := conn.Subprotocol() == SubprotocolV1FeedTimeZone || recallNegotiated
	if helloMsg.TimeZone != "" && !timeZoneNegotiated {
		closeWithError(0, voiceproto.ErrCodeInvalidMessage, "invalid session.hello message", websocket.CloseProtocolError)
		return
	}
	feedCorrelation := conn.Subprotocol() == SubprotocolV1Feed || timeZoneNegotiated

	handle := newConnHandle()
	rec, prevSupersede, err := h.registry.AttachOrCreate(
		snap.UserID,
		snap.Identity,
		helloMsg.SessionID,
		handle,
		func(sessionID string, snapBox *authSnapshotBox) (*voiceproto.Session, func(), error) {
			return h.buildSession(connCtx, snap, snapBox, sessionID, recallNegotiated, voiceproto.SessionConfig{
				SessionID:            sessionID,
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
			})
		},
	)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			closeWithError(0, voiceproto.ErrCodeSessionNotFound, "session not found", websocket.ClosePolicyViolation)
			return
		}
		if errors.Is(err, ErrProviderNotConfigured) {
			closeWithError(0, voiceproto.ErrCodeProviderError, "voice provider is not configured", websocket.ClosePolicyViolation)
			return
		}
		closeWithError(0, voiceproto.ErrCodeInvalidMessage, "failed to attach session", websocket.CloseInternalServerErr)
		return
	}
	// Refresh the live AuthSnapshot on the SessionRecord so reconnects to an
	// existing session_id propagate updated token expiry, session generation,
	// and identity caveats into the per-session delegate dispatcher.
	rec.SetAuthSnapshot(snap)
	rec.Session.SetFeedCorrelation(feedCorrelation)
	rec.Session.SetRecall(newSessionRecaller(h.deps, rec.CurrentAuthSnapshot), recallNegotiated)
	rec.Session.SetBrowserTimeZone(helloMsg.TimeZone)
	rec.Session.SetAutoTurnsAllowed(h.deps.AutoTurnsEnabled())
	if prevSupersede != nil {
		prevSupersede()
	}

	// Subscribe to delayed-reply wake events BEFORE listing pending rows so no
	// wake firing during initial catch-up can be missed.
	replyWakeCh, replyWakeUnsub := h.deps.SubscribeReplyWakes(snap.UserID)
	if replyWakeUnsub == nil {
		replyWakeUnsub = func() {}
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

	var monitorWG sync.WaitGroup
	var workerWG sync.WaitGroup
	cleanClose := false
	defer func() {
		unregisterOutbound()
		cancelConn()
		replyWakeUnsub()
		monitorWG.Wait()
		workerWG.Wait()
		stillOwner := h.registry.Detach(rec.SessionID, handle)
		if evictOnExit.Load() {
			h.registry.Evict(rec.SessionID)
		} else if stillOwner && !cleanClose {
			rec.Session.Disconnect()
		}
		_ = conn.Close()
		h.logger().Info("voice session closed",
			"session_id", rec.SessionID,
			"user_id", snap.UserID,
			"client_kind", string(helloMsg.ClientKind),
			"epoch", rec.Session.Epoch(),
		)
	}()

	ready, err := rec.Session.HandleHello(connCtx, helloMsg)
	if err != nil {
		closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "failed to process session.hello", websocket.CloseProtocolError)
		return
	}
	flushReplyAcks(rec)
	if err := flushOutbound(rec); err != nil {
		return
	}

	deliverResolvedReply := func(resolved ResolvedReply) {
		rec.TrackReplyMeta(resolved.Incoming.MessageID, resolved.ReplyID, resolved.SenderAgentID)
		if err := rec.Session.DeliverDelayedReply(connCtx, resolved.Incoming); err != nil {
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
			if res := h.deps.RecheckStanding(ctx, snap); res != StandingAllowed {
				closeForStanding(t.Epoch, res)
				return errTurnStandingDenied
			}
			if rec.Session.Epoch() != t.Epoch {
				return errTurnEpochChanged
			}
			return nil
		}
		onResult := func(t *voiceproto.CommittedTurn, err error) {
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
			case <-ready:
				// Signals coalesce: drain until the queue is empty.
				rec.Session.RunQueuedTurns(connCtx, execGate, onResult)
			}
		}
	}()

	// Step 2c: Asynchronous initial catch-up of any already-pending replies
	// (deduped by MessageID) so the main read loop starts immediately after
	// session.ready and never buffers paced client frames behind synthesis.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		initialReplies, listErr := h.deps.ListPendingReplies(connCtx, snap)
		if listErr != nil {
			return
		}
		for _, r := range initialReplies {
			if connCtx.Err() != nil {
				return
			}
			deliverResolvedReply(r)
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

		for {
			select {
			case <-connCtx.Done():
				_ = conn.Close()
				return
			case <-handle.supersedeCh:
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
				closeWithError(rec.Session.Epoch(), errCode, errMsg, wsCode)
				cancelConn()
				return
			case wake, ok := <-replyWakeCh:
				if !ok {
					replyWakeCh = nil
					continue
				}
				if res := h.deps.RecheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), res)
					return
				}
				if resolved, allowed, err := h.deps.ResolvePendingReply(connCtx, snap, wake.ReplyID); err == nil && allowed && resolved != nil {
					deliverResolvedReply(*resolved)
				}
			case <-recheckTicker.C:
				if res := h.deps.RecheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), res)
					return
				}
			case <-idleTicker.C:
				if outcome := rec.Session.CheckIdleTimeoutOutcome(); outcome.TimedOut {
					closeReason := string(voiceproto.CloseCodeIdleTimeout)
					if outcome.InterruptedInFlightTurn {
						closeReason = voiceproto.CloseReasonIdleTimeoutInFlightTurn
						h.logger().Warn("voice session idle timeout interrupted in-flight turn",
							"session_id", rec.SessionID,
							"user_id", snap.UserID,
							"client_kind", string(helloMsg.ClientKind),
							"epoch", rec.Session.Epoch(),
							"interrupted_in_flight_turn", true,
						)
					}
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
				sendClose(websocket.CloseMessageTooBig, "message_too_big")
			}
			return
		}

		now := h.cfg.Clock()
		switch mt {
		case websocket.BinaryMessage:
			if !inputLimiter.Allow(now) {
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodePolicyViolation, "input audio frame rate limit exceeded", websocket.ClosePolicyViolation)
				return
			}
			frame, err := voiceproto.DecodeAudioFrame(data)
			if err != nil {
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "invalid binary audio frame", websocket.CloseProtocolError)
				return
			}
			if err := utterance.Add(now, int64(len(frame.Payload))); err != nil {
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodePolicyViolation, err.Error(), websocket.ClosePolicyViolation)
				return
			}
			if err := rec.Session.HandleInputFrame(frame); err != nil {
				_ = flushOutbound(rec)
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "invalid input audio frame state", websocket.CloseProtocolError)
				return
			}
			if err := flushOutbound(rec); err != nil {
				return
			}

		case websocket.TextMessage:
			if !controlLimiter.Allow(now) {
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodePolicyViolation, "control message rate limit exceeded", websocket.ClosePolicyViolation)
				return
			}
			msg, err := voiceproto.UnmarshalMessage(data)
			if err != nil {
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "invalid control message", websocket.CloseProtocolError)
				return
			}

			switch m := msg.(type) {
			case voiceproto.InputStartMessage:
				if res := h.deps.RecheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), res)
					return
				}
				utterance.Start(now)
				prompt := ""
				if h.isSimulatorMode() {
					prompt = DefaultSimPrompt
				}
				if err := rec.Session.HandleInputStart(m, uuid.NewString(), prompt); err != nil {
					_ = flushOutbound(rec)
					closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "failed to start input", websocket.CloseProtocolError)
					return
				}

			case voiceproto.InputEndMessage:
				if m.Disposition == voiceproto.InputDispositionCommit {
					if res := h.deps.RecheckStanding(connCtx, snap); res != StandingAllowed {
						closeForStanding(rec.Session.Epoch(), res)
						return
					}
					matchesActive := rec.Session.MatchesActiveInput(m.UtteranceID, m.StreamID)
					if matchesActive {
						if err := utterance.CheckDuration(now); err != nil {
							utterance.Reset()
							closeWithError(rec.Session.Epoch(), voiceproto.ErrCodePolicyViolation, err.Error(), websocket.ClosePolicyViolation)
							return
						}
						utterance.Reset()
					}
					res, err := rec.Session.AdmitCommit(connCtx, m)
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
						_ = writeText(h.turnError(rec, m.Epoch, voiceproto.ErrCodeInvalidMessage, "", "voice input did not match an active recording", "", m.UtteranceID))
					case err != nil:
						_ = flushOutbound(rec)
					case res.Outcome == voiceproto.AdmitRejectedBusy:
						h.logProviderError(rec.SessionID, snap.UserID, rec.Session.Epoch(), voiceproto.ErrorStageTurnBusy, errTurnBusy)
						_ = writeText(h.turnError(rec, rec.Session.Epoch(), voiceproto.ErrCodeProviderError, voiceproto.ErrorStageTurnBusy, "voice turn already in progress", res.RequestID, res.UtteranceID))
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
				_ = rec.Session.HandlePlaybackAck(connCtx, m)
				flushReplyAcks(rec)

			case voiceproto.CardActionMessage:
				if res := h.deps.RecheckStanding(connCtx, snap); res != StandingAllowed {
					closeForStanding(rec.Session.Epoch(), res)
					return
				}
				if m.Action == voiceproto.CardActionSelected {
					if _, senderAgentID, ok := rec.ReplyMeta(m.MessageID); ok && senderAgentID != "" {
						if !h.deps.CheckReplyAccess(connCtx, snap, senderAgentID) {
							_ = writeText(voiceproto.SessionErrorMessage{
								V:           voiceproto.ProtocolVersion,
								Type:        voiceproto.TypeSessionError,
								Epoch:       rec.Session.Epoch(),
								Code:        voiceproto.ErrCodeForbidden,
								Message:     "access to replying agent has been revoked",
								Recoverable: true,
							})
							continue
						}
					}
				}
				if err := rec.Session.HandleCardAction(connCtx, m); err != nil {
					flushMu.Lock()
					hasErr := false
					for _, it := range rec.Session.DrainOutboundOrdered() {
						var werr error
						if it.Frame != nil {
							werr = writeBinary(*it.Frame)
						} else {
							if it.Message.MessageType() == voiceproto.TypeSessionError {
								hasErr = true
							}
							werr = writeText(it.Message)
						}
						if werr != nil {
							flushMu.Unlock()
							return
						}
					}
					flushMu.Unlock()
					if !hasErr {
						_ = writeText(voiceproto.SessionErrorMessage{
							V:           voiceproto.ProtocolVersion,
							Type:        voiceproto.TypeSessionError,
							Epoch:       rec.Session.Epoch(),
							Code:        voiceproto.ErrCodeInvalidMessage,
							Message:     "unknown or ineligible reply card",
							Recoverable: true,
						})
					}
					continue
				}
				flushReplyAcks(rec)

			case voiceproto.ActivityUpdateMessage:
				_ = rec.Session.HandleActivityUpdate(connCtx, m)

			case voiceproto.SessionCancelMessage:
				_ = rec.Session.HandleSessionCancel(m)

			case voiceproto.SessionCloseMessage:
				_ = rec.Session.HandleClose(m)
				_ = flushOutbound(rec)
				cleanClose = true
				sendClose(websocket.CloseNormalClosure, string(m.Code))
				return

			default:
				closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "unexpected control message type", websocket.CloseProtocolError)
				return
			}

			if err := flushOutbound(rec); err != nil {
				return
			}

		default:
			closeWithError(rec.Session.Epoch(), voiceproto.ErrCodeInvalidMessage, "unsupported WebSocket frame type", websocket.CloseProtocolError)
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
