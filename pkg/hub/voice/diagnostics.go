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
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/gorilla/websocket"
)

// VoiceRefHeader is the HTTP response header carrying the server-allocated
// opaque connection reference on pre-upgrade rejections and 101 upgrades.
const VoiceRefHeader = "X-Scion-Voice-Ref"

// crockfordBase32 is the lowercase Crockford Base32 alphabet (32 unambiguous
// symbols; omits i, l, o, u).
const crockfordBase32 = "0123456789abcdefghjkmnpqrstvwxyz"

// newOpaqueRef generates a short-lived, cryptographically random 40-bit
// Crockford Base32 reference with the given prefix (e.g. "vref-", "vt-",
// "vr-", "vp-"). It embeds no user ID, session ID, timestamp, or sequence.
func newOpaqueRef(prefix string) string {
	var raw [5]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return prefix + "00000000"
	}
	v := (uint64(raw[0]) << 32) |
		(uint64(raw[1]) << 24) |
		(uint64(raw[2]) << 16) |
		(uint64(raw[3]) << 8) |
		uint64(raw[4])

	var out [8]byte
	for i := range out {
		out[i] = crockfordBase32[(v>>(35-5*uint(i)))&0x1f]
	}
	return prefix + string(out[:])
}

func newConnRef() string  { return newOpaqueRef("vref-") }
func newTurnRef() string  { return newOpaqueRef("vt-") }
func newReplyRef() string { return newOpaqueRef("vr-") }
func newPlayRef() string  { return newOpaqueRef("vp-") }

// CloseReason is a closed-set, content-free reason enum for Voice Mode HTTP
// rejections and WebSocket closes.
type CloseReason string

const (
	// 1008 policy violation split reasons.
	CloseReasonResumeMissing       CloseReason = "resume_missing"
	CloseReasonProviderUnavailable CloseReason = "provider_unavailable"
	CloseReasonInputRateLimit      CloseReason = "input_rate_limit"
	CloseReasonControlRateLimit    CloseReason = "control_rate_limit"
	CloseReasonDurationLimit       CloseReason = "duration_limit"
	CloseReasonSizeLimit           CloseReason = "size_limit"

	// 4401 internal standing reasons (all map to "unauthorized" externally).
	CloseReasonExpired                 CloseReason = "expired"
	CloseReasonRevoked                 CloseReason = "revoked"
	CloseReasonVerificationUnavailable CloseReason = "verification_unavailable"

	// Other standing reasons.
	CloseReasonForbidden          CloseReason = "forbidden"
	CloseReasonExperimentDisabled CloseReason = "experiment_disabled"

	// Lifecycle / normal / going away reasons.
	CloseReasonHelloTimeout            CloseReason = "hello_timeout"
	CloseReasonSuperseded              CloseReason = "superseded"
	CloseReasonIdleTimeout             CloseReason = "idle_timeout"
	CloseReasonIdleTimeoutInFlightTurn CloseReason = "idle_timeout_in_flight_turn"
	CloseReasonClientClose             CloseReason = "client_close"
	CloseReasonConfigChanged           CloseReason = "config_changed"
	CloseReasonServerShutdown          CloseReason = "server_shutdown"

	// Protocol / limits / internal reasons.
	CloseReasonProtocolError CloseReason = "protocol_error"
	CloseReasonMessageTooBig CloseReason = "message_too_big"
	CloseReasonInternalError CloseReason = "internal_error"

	// Pre-upgrade HTTP rejection reasons.
	CloseReasonHTTPMethodNotAllowed       CloseReason = "http_method_not_allowed"
	CloseReasonHTTPExperimentDisabled     CloseReason = "http_experiment_disabled"
	CloseReasonHTTPQueryRejected          CloseReason = "http_query_rejected"
	CloseReasonHTTPOriginRejected         CloseReason = "http_origin_rejected"
	CloseReasonHTTPUnauthorized           CloseReason = "http_unauthorized"
	CloseReasonHTTPForbidden              CloseReason = "http_forbidden"
	CloseReasonHTTPUpgradeRequired        CloseReason = "http_upgrade_required"
	CloseReasonHTTPSubprotocolUnsupported CloseReason = "http_subprotocol_unsupported"
	CloseReasonHTTPConcurrencyLimit       CloseReason = "http_concurrency_limit"
	CloseReasonHTTPUpgradeFailed          CloseReason = "http_upgrade_failed"

	// Transport / peer reasons.
	CloseReasonClientWSClose  CloseReason = "client_ws_close"
	CloseReasonTransportEOF   CloseReason = "transport_eof"
	CloseReasonTransportError CloseReason = "transport_error"
	CloseReasonUnknown        CloseReason = "unknown"
)

// SanitizeCloseReason returns r if it is in the closed CloseReason allowlist,
// and CloseReasonUnknown otherwise.
func SanitizeCloseReason(r CloseReason) CloseReason {
	switch r {
	case CloseReasonResumeMissing,
		CloseReasonProviderUnavailable,
		CloseReasonInputRateLimit,
		CloseReasonControlRateLimit,
		CloseReasonDurationLimit,
		CloseReasonSizeLimit,
		CloseReasonExpired,
		CloseReasonRevoked,
		CloseReasonVerificationUnavailable,
		CloseReasonForbidden,
		CloseReasonExperimentDisabled,
		CloseReasonHelloTimeout,
		CloseReasonSuperseded,
		CloseReasonIdleTimeout,
		CloseReasonIdleTimeoutInFlightTurn,
		CloseReasonClientClose,
		CloseReasonConfigChanged,
		CloseReasonServerShutdown,
		CloseReasonProtocolError,
		CloseReasonMessageTooBig,
		CloseReasonInternalError,
		CloseReasonHTTPMethodNotAllowed,
		CloseReasonHTTPExperimentDisabled,
		CloseReasonHTTPQueryRejected,
		CloseReasonHTTPOriginRejected,
		CloseReasonHTTPUnauthorized,
		CloseReasonHTTPForbidden,
		CloseReasonHTTPUpgradeRequired,
		CloseReasonHTTPSubprotocolUnsupported,
		CloseReasonHTTPConcurrencyLimit,
		CloseReasonHTTPUpgradeFailed,
		CloseReasonClientWSClose,
		CloseReasonTransportEOF,
		CloseReasonTransportError,
		CloseReasonUnknown:
		return r
	default:
		return CloseReasonUnknown
	}
}

// ExternalCloseReason maps an internal Hub CloseReason onto the wire/UI-safe
// external vocabulary. All three 4401 standing details (expired, revoked,
// verification_unavailable) collapse to "unauthorized" so private account
// standing details are never exposed externally.
func ExternalCloseReason(r CloseReason) string {
	switch SanitizeCloseReason(r) {
	case CloseReasonExpired, CloseReasonRevoked, CloseReasonVerificationUnavailable:
		return "unauthorized"
	case CloseReasonResumeMissing,
		CloseReasonProviderUnavailable,
		CloseReasonInputRateLimit,
		CloseReasonControlRateLimit,
		CloseReasonDurationLimit,
		CloseReasonSizeLimit,
		CloseReasonForbidden,
		CloseReasonExperimentDisabled,
		CloseReasonHelloTimeout,
		CloseReasonSuperseded,
		CloseReasonIdleTimeout,
		CloseReasonIdleTimeoutInFlightTurn,
		CloseReasonClientClose,
		CloseReasonConfigChanged,
		CloseReasonServerShutdown,
		CloseReasonProtocolError,
		CloseReasonMessageTooBig,
		CloseReasonInternalError:
		return string(r)
	case CloseReasonClientWSClose, CloseReasonTransportEOF, CloseReasonTransportError:
		return "network_close"
	default:
		return string(CloseReasonUnknown)
	}
}

// InitiatingSide identifies which party initiated a Voice Mode disconnect.
type InitiatingSide string

const (
	InitiatingSideServer  InitiatingSide = "server"
	InitiatingSideClient  InitiatingSide = "client"
	InitiatingSideNetwork InitiatingSide = "network"
	InitiatingSideUnknown InitiatingSide = "unknown"
)

// SanitizeInitiatingSide returns s if it is allowlisted, else InitiatingSideUnknown.
func SanitizeInitiatingSide(s InitiatingSide) InitiatingSide {
	switch s {
	case InitiatingSideServer, InitiatingSideClient, InitiatingSideNetwork, InitiatingSideUnknown:
		return s
	default:
		return InitiatingSideUnknown
	}
}

// DiagStage identifies a lifecycle stage in Voice Mode diagnostics.
type DiagStage string

const (
	DiagStageHTTPAdmit       DiagStage = "http.admit"
	DiagStageWSUpgrade       DiagStage = "ws.upgrade"
	DiagStageWSHelloRead     DiagStage = "ws.hello_read"
	DiagStageWSHelloValidate DiagStage = "ws.hello_validate"
	DiagStageWSStandingCheck DiagStage = "ws.standing_check"
	DiagStageWSSessionAttach DiagStage = "ws.session_attach"
	DiagStageWSReadySent     DiagStage = "ws.ready_sent"
	DiagStageWSClosed        DiagStage = "ws.closed"
	DiagStageUnknown         DiagStage = "unknown"
)

// SanitizeDiagStage returns s if it is allowlisted, else DiagStageUnknown.
func SanitizeDiagStage(s DiagStage) DiagStage {
	switch s {
	case DiagStageHTTPAdmit,
		DiagStageWSUpgrade,
		DiagStageWSHelloRead,
		DiagStageWSHelloValidate,
		DiagStageWSStandingCheck,
		DiagStageWSSessionAttach,
		DiagStageWSReadySent,
		DiagStageWSClosed,
		DiagStageUnknown:
		return s
	default:
		return DiagStageUnknown
	}
}

// DiagOutcome identifies the bounded outcome of a diagnostic stage event.
type DiagOutcome string

const (
	DiagOutcomeOK       DiagOutcome = "ok"
	DiagOutcomeRejected DiagOutcome = "rejected"
	DiagOutcomeFailed   DiagOutcome = "failed"
	DiagOutcomeTimeout  DiagOutcome = "timeout"
	DiagOutcomeClosed   DiagOutcome = "closed"
	DiagOutcomeUnknown  DiagOutcome = "unknown"
)

// SpeechFailedReason is the closed-set reason enum for speech_failed outcomes.
type SpeechFailedReason string

const (
	SpeechFailedSynthesisFailed       SpeechFailedReason = "synthesis_failed"
	SpeechFailedTranscriptMissing     SpeechFailedReason = "transcript_missing"
	SpeechFailedTranscriptPartial     SpeechFailedReason = "transcript_partial"
	SpeechFailedTranscriptDense       SpeechFailedReason = "transcript_dense"
	SpeechFailedTranscriptMismatch    SpeechFailedReason = "transcript_mismatch"
	SpeechFailedPlaybackStartFailed   SpeechFailedReason = "playback_start_failed"
	SpeechFailedBrowserPlaybackFailed SpeechFailedReason = "browser_playback_failed"
	SpeechFailedUnknown               SpeechFailedReason = "unknown"
)

// SanitizeSpeechFailedReason returns r if it is allowlisted, else SpeechFailedUnknown.
func SanitizeSpeechFailedReason(r SpeechFailedReason) SpeechFailedReason {
	switch r {
	case SpeechFailedSynthesisFailed,
		SpeechFailedTranscriptMissing,
		SpeechFailedTranscriptPartial,
		SpeechFailedTranscriptDense,
		SpeechFailedTranscriptMismatch,
		SpeechFailedPlaybackStartFailed,
		SpeechFailedBrowserPlaybackFailed,
		SpeechFailedUnknown:
		return r
	default:
		return SpeechFailedUnknown
	}
}

// classifyReadClose maps a WebSocket read or transport error to a safe
// (wsCode, CloseReason, InitiatingSide) tuple without ever inspecting or
// emitting raw error strings.
func classifyReadClose(err error) (int, CloseReason, InitiatingSide) {
	if err == nil {
		return 0, CloseReasonUnknown, InitiatingSideUnknown
	}
	if errors.Is(err, websocket.ErrReadLimit) {
		return websocket.CloseMessageTooBig, CloseReasonMessageTooBig, InitiatingSideServer
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		if closeErr.Code == websocket.CloseAbnormalClosure {
			return websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork
		}
		return closeErr.Code, CloseReasonClientWSClose, InitiatingSideClient
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return websocket.CloseAbnormalClosure, CloseReasonTransportError, InitiatingSideNetwork
	}
	return 0, CloseReasonUnknown, InitiatingSideUnknown
}

func diagBuildID() string {
	commit := strings.TrimSpace(version.GetCommit())
	if commit != "" && commit != "unknown" {
		if len(commit) > 8 {
			return commit[:8]
		}
		return commit
	}
	short := strings.TrimSpace(version.Short())
	if short != "" && short != "dev" {
		return short
	}
	return "unknown"
}

// connDiagTracker maintains per-connection content-free diagnostic state and
// emits structured slog events for a single WebSocket upgrade attempt.
type connDiagTracker struct {
	mu           sync.Mutex
	logger       *slog.Logger
	connRef      string
	build        string
	connStart    time.Time
	clock        func() time.Time
	seq          atomic.Uint64
	userID       string
	sessionID    string
	priorConnRef string
	clientKind   string
	subprotocol  string
	diagV1       bool
	stage        DiagStage

	closeRecorded  bool
	closeLogged    bool
	wsCloseCode    int
	closeReason    CloseReason
	initiatingSide InitiatingSide
	closedByServer bool
	cleanClose     bool
	closeStage     DiagStage
}

func newConnDiagTracker(logger *slog.Logger, clock func() time.Time) *connDiagTracker {
	if logger == nil {
		logger = slog.Default()
	}
	if clock == nil {
		clock = time.Now
	}
	return &connDiagTracker{
		logger:    logger,
		connRef:   newConnRef(),
		build:     diagBuildID(),
		connStart: time.Now(),
		clock:     clock,
		userID:    "unauthenticated",
		stage:     DiagStageHTTPAdmit,
	}
}

func (d *connDiagTracker) ConnRef() string { return d.connRef }

func (d *connDiagTracker) nextSeq() uint64 { return d.seq.Add(1) }

func (d *connDiagTracker) elapsedMs() int64 {
	ms := time.Since(d.connStart).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (d *connDiagTracker) nowUTC() time.Time {
	return d.clock().UTC()
}

func (d *connDiagTracker) SetUserID(userID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if strings.TrimSpace(userID) != "" {
		d.userID = userID
	}
}

func (d *connDiagTracker) SetSubprotocol(subprotocol string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subprotocol = subprotocol
}

func (d *connDiagTracker) SetStage(stage DiagStage) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stage = SanitizeDiagStage(stage)
}

func (d *connDiagTracker) Stage() DiagStage {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stage
}

func (d *connDiagTracker) SetHello(clientKind string, diagV1 bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clientKind = clientKind
	d.diagV1 = diagV1
}

func (d *connDiagTracker) DiagV1() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.diagV1
}

func (d *connDiagTracker) SetSession(sessionID, priorConnRef string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessionID = sessionID
	d.priorConnRef = priorConnRef
}

// RecordClose records the first close cause observed for this connection.
// Subsequent calls are ignored so teardown errors never overwrite the root cause.
func (d *connDiagTracker) RecordClose(stage DiagStage, wsCode int, reason CloseReason, side InitiatingSide, closedByServer, cleanClose bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closeRecorded {
		return
	}
	d.closeRecorded = true
	if stage != "" {
		d.closeStage = SanitizeDiagStage(stage)
	} else {
		d.closeStage = d.stage
	}
	d.wsCloseCode = wsCode
	d.closeReason = SanitizeCloseReason(reason)
	d.initiatingSide = SanitizeInitiatingSide(side)
	d.closedByServer = closedByServer
	d.cleanClose = cleanClose
}

// LogHTTPRejected emits a structured content-free log for a pre-upgrade HTTP
// rejection or failed WebSocket upgrade.
func (d *connDiagTracker) LogHTTPRejected(stage DiagStage, httpStatus int, reason CloseReason) {
	d.mu.Lock()
	userID := d.userID
	d.mu.Unlock()

	outcome := DiagOutcomeRejected
	if stage == DiagStageWSUpgrade {
		outcome = DiagOutcomeFailed
	}

	httpStatusAttr := any("unknown")
	if httpStatus > 0 {
		httpStatusAttr = httpStatus
	}

	d.logger.Info("voice.http.rejected",
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", "voice.handler",
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.nowUTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"stage", string(SanitizeDiagStage(stage)),
		"outcome", string(outcome),
		"http_status", httpStatusAttr,
		"close_reason", string(SanitizeCloseReason(reason)),
		"initiating_side", string(InitiatingSideServer),
	)
}

// LogReady emits a structured content-free log once session.ready is flushed.
func (d *connDiagTracker) LogReady(epoch uint64, resumed bool) {
	d.mu.Lock()
	userID := d.userID
	sessionID := d.sessionID
	priorConnRef := d.priorConnRef
	clientKind := d.clientKind
	subprotocol := d.subprotocol
	diagV1 := d.diagV1
	d.stage = DiagStageWSReadySent
	d.mu.Unlock()

	attrs := []any{
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", "voice.handler",
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.nowUTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"session_id", sessionID,
		"stage", string(DiagStageWSReadySent),
		"outcome", string(DiagOutcomeOK),
		"client_kind", clientKind,
		"epoch", epoch,
		"subprotocol", subprotocol,
		"diag_v1", diagV1,
		"resumed", resumed,
	}
	if priorConnRef != "" {
		attrs = append(attrs, "prior_conn_ref", priorConnRef)
	}
	d.logger.Info("voice.conn.ready", attrs...)
}

// LogClose emits the single terminal structured content-free close event for
// this connection (pre-hello, pre-attach, or post-ready).
func (d *connDiagTracker) LogClose() {
	d.mu.Lock()
	if d.closeLogged {
		d.mu.Unlock()
		return
	}
	d.closeLogged = true
	userID := d.userID
	sessionID := d.sessionID
	priorConnRef := d.priorConnRef
	clientKind := d.clientKind
	subprotocol := d.subprotocol
	diagV1 := d.diagV1
	stage := d.stage
	wsCode := d.wsCloseCode
	reason := d.closeReason
	side := d.initiatingSide
	closedByServer := d.closedByServer
	cleanClose := d.cleanClose
	if d.closeRecorded {
		stage = d.closeStage
	} else {
		reason = CloseReasonUnknown
		side = InitiatingSideUnknown
	}
	d.mu.Unlock()

	outcome := DiagOutcomeClosed
	switch reason {
	case CloseReasonHelloTimeout, CloseReasonIdleTimeout, CloseReasonIdleTimeoutInFlightTurn:
		outcome = DiagOutcomeTimeout
	}

	attrs := []any{
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", "voice.handler",
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.nowUTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"stage", string(SanitizeDiagStage(stage)),
		"outcome", string(outcome),
		"ws_close_code", wsCode,
		"close_reason", string(SanitizeCloseReason(reason)),
		"initiating_side", string(SanitizeInitiatingSide(side)),
		"closed_by_server", closedByServer,
		"clean_close", cleanClose,
		"diag_v1", diagV1,
	}
	if sessionID != "" {
		attrs = append(attrs, "session_id", sessionID)
	}
	if priorConnRef != "" {
		attrs = append(attrs, "prior_conn_ref", priorConnRef)
	}
	if clientKind != "" {
		attrs = append(attrs, "client_kind", clientKind)
	}
	if subprotocol != "" {
		attrs = append(attrs, "subprotocol", subprotocol)
	}
	d.logger.Info("voice.conn.closed", attrs...)
}
