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

package voiceclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const (
	// DefaultVoiceWSPath is the shared Hub Voice Mode WebSocket endpoint path
	// used by both Web and CLI clients (coordinated with VM-1B-ws).
	DefaultVoiceWSPath = "/api/v1/voice/ws"

	// VoiceSubprotocol is the v1 WebSocket subprotocol sent in
	// Sec-WebSocket-Protocol per the shared Hub Voice Mode contract.
	VoiceSubprotocol = "scion.voice.v1"

	// MaxWSFrameBytes is the maximum inbound WebSocket frame size (128 KiB).
	MaxWSFrameBytes = 128 * 1024

	// MaxCursorIDs bounds completed_ids and superseded_ids in PlaybackCursor.
	MaxCursorIDs = 256

	// Hub Voice Mode post-upgrade WebSocket close codes (VM-1B-ws contract).
	CloseCodeAuthExpired        = 4401
	CloseCodeAccountSuspended   = 4403
	CloseCodeExperimentDisabled = 4404

	// Visible mic privacy labels shown in the CLI status UI.
	VisibleStateMicOff   = "Mic off"
	VisibleStateOnDevice = "On device"
	VisibleStateSending  = "Sending"

	// defaultWriteTimeout bounds a single WebSocket control or media write.
	defaultWriteTimeout = 5 * time.Second
	// defaultHandshakeTimeout bounds the session.hello -> session.ready exchange.
	defaultHandshakeTimeout = 10 * time.Second
	// defaultDrainTimeout bounds graceful playback drain after playback.end(generated).
	defaultDrainTimeout = 5 * time.Second
)

var (
	// ErrNotConnected is returned when an operation requires an active
	// WebSocket session (e.g., StartTalk after transport loss).
	ErrNotConnected = errors.New("voice session is not connected")

	// ErrAlreadyTalking is returned when StartTalk is called while capture is
	// already active.
	ErrAlreadyTalking = errors.New("push-to-talk capture is already active")
)

// MicStateLabel returns the canonical user-visible label for a v1 MicState.
func MicStateLabel(s voiceproto.MicState) string {
	switch s {
	case voiceproto.MicStateSending:
		return VisibleStateSending
	case voiceproto.MicStateOnDevice:
		return VisibleStateOnDevice
	default:
		return VisibleStateMicOff
	}
}

// BuildWebSocketURL converts a Hub HTTP(S) endpoint URL and a WebSocket path
// (such as DefaultVoiceWSPath) into a ws:// or wss:// URL.
func BuildWebSocketURL(hubEndpoint, wsPath string) (string, error) {
	if strings.TrimSpace(hubEndpoint) == "" {
		return "", errors.New("hub endpoint is empty")
	}
	u, err := url.Parse(strings.TrimSpace(hubEndpoint))
	if err != nil {
		return "", fmt.Errorf("parse hub endpoint: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
		// already a WebSocket scheme
	default:
		return "", fmt.Errorf("unsupported hub endpoint scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("hub endpoint missing host")
	}
	if u.RawQuery != "" {
		return "", errors.New("hub endpoint must not include query parameters for voice WebSocket")
	}
	if wsPath == "" {
		wsPath = DefaultVoiceWSPath
	}
	if strings.Contains(wsPath, "?") {
		return "", errors.New("voice WebSocket path must not include query parameters")
	}
	if !strings.HasPrefix(wsPath, "/") {
		wsPath = "/" + wsPath
	}
	basePath := strings.TrimRight(u.Path, "/")
	u.Path = basePath + wsPath
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// UpgradeError describes a refused WebSocket handshake from the Hub, including
// experiment-disabled responses (hub.voice_mode off) and auth rejections.
type UpgradeError struct {
	StatusCode int
	Code       string
	Message    string
	Err        error
}

func (e *UpgradeError) Error() string {
	if e.Code == "experiment_disabled" || e.StatusCode == http.StatusNotFound {
		msg := e.Message
		if msg == "" {
			msg = "voice mode endpoint unavailable on this Hub (ensure the hub.voice_mode experiment is enabled)"
		}
		return fmt.Sprintf("voice mode unavailable (HTTP %d): %s", e.StatusCode, msg)
	}
	if e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden {
		msg := e.Message
		if msg == "" {
			msg = http.StatusText(e.StatusCode)
		}
		return fmt.Sprintf("voice mode authentication/authorization failed (HTTP %d): %s", e.StatusCode, msg)
	}
	if e.StatusCode == http.StatusTooManyRequests {
		msg := e.Message
		if msg == "" {
			msg = "too many concurrent voice sessions for this user"
		}
		return fmt.Sprintf("voice mode connection limit reached (HTTP %d): %s", e.StatusCode, msg)
	}
	if e.Message != "" {
		return fmt.Sprintf("voice mode connection refused (HTTP %d): %s", e.StatusCode, e.Message)
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("voice mode connection refused (HTTP %d): %v", e.StatusCode, e.Err)
	}
	return fmt.Sprintf("voice mode connection failed: %v", e.Err)
}

func (e *UpgradeError) Unwrap() error { return e.Err }

// Callbacks receives asynchronous events from a Client. Every callback is
// optional (nil callbacks are ignored) and is invoked without holding the
// Client's internal state lock.
type Callbacks struct {
	OnStateChange   func(state voiceproto.MicState, visibleLabel string)
	OnReady         func(msg voiceproto.SessionReadyMessage)
	OnToolResult    func(msg voiceproto.ToolResultMessage)
	OnReplyCard     func(msg voiceproto.ReplyCardMessage)
	OnCaption       func(msg voiceproto.CaptionUpdateMessage)
	OnPlaybackStart func(msg voiceproto.PlaybackStartMessage)
	OnPlaybackEnd   func(msg voiceproto.PlaybackEndMessage)
	OnSessionError  func(msg voiceproto.SessionErrorMessage)
	OnSessionClose  func(msg voiceproto.SessionCloseMessage)
	OnTransportLost func(err error)
	OnAudioError    func(op string, err error)
}

// Config configures a Voice Mode CLI WebSocket Client.
type Config struct {
	// WSURL is the full ws:// or wss:// URL of the Hub voice endpoint.
	WSURL string
	// BearerToken is sent as Authorization: Bearer <token> when non-empty.
	BearerToken string
	// ApplyHeaders optionally attaches transport-layer headers (e.g. IAP) to
	// the WebSocket upgrade request.
	ApplyHeaders func(http.Header) error
	// Audio provides capture and playback streams. Defaults to
	// NewSystemAudioProvider() when nil.
	Audio AudioProvider
	// Format is the preferred audio format requested in session.hello.
	// Defaults to voiceproto.DefaultAudioFormat() when zero.
	Format voiceproto.AudioFormat
	// RequestedCreditWindow is the bounded playback credit window requested in
	// session.hello. Defaults to voiceproto.DefaultCreditWindowFrames when <= 0.
	RequestedCreditWindow int
	// SessionID optionally resumes a prior session on reconnect.
	SessionID string
	// Cursor optionally supplies a playback cursor for reconnect reconciliation.
	Cursor *voiceproto.PlaybackCursor
	// TimeZone is the listener's IANA zone. It is advertised through the
	// scion.voice.v1.feed.tz subprotocol and sent in session.hello only when the
	// Hub selected that subprotocol; older Hubs never see the field.
	TimeZone string
	// Dialer optionally overrides the WebSocket dialer (for tests/custom TLS).
	Dialer *websocket.Dialer
	// HandshakeTimeout bounds session.hello -> session.ready.
	HandshakeTimeout time.Duration
	// WriteTimeout bounds each WebSocket write.
	WriteTimeout time.Duration
	// DrainTimeout bounds graceful playback drain after playback.end(generated)
	// before falling back to hard close. Defaults to 5s.
	DrainTimeout time.Duration
	// Callbacks receives protocol and lifecycle notifications.
	Callbacks Callbacks
}

type captureHandle struct {
	utteranceID string
	streamID    uint32
	stream      CaptureStream
	cancel      context.CancelFunc
	done        chan struct{}
}

type playbackHandle struct {
	mu          sync.Mutex
	playbackID  string
	streamID    uint32
	generation  uint64
	startSeq    int64
	lastAcked   int64
	endReceived bool
	endReason   voiceproto.PlaybackEndReason
	lastSentSeq int64
	draining    bool
	completed   bool
	stream      PlaybackStream // nil when degrading without playback hardware
	closed      bool
}

func (p *playbackHandle) writeFrame(ctx context.Context, seq int64, payload []byte) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return io.ErrClosedPipe
	}
	stream := p.stream
	p.mu.Unlock()

	// Write outside p.mu so stop(true) can flush and close a stalled output
	// stream without deadlocking against an in-progress WriteFrame.
	if stream != nil {
		if err := stream.WriteFrame(ctx, payload); err != nil {
			return err
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return io.ErrClosedPipe
	}
	if seq > p.lastAcked {
		p.lastAcked = seq
	}
	return nil
}

func (p *playbackHandle) drain(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return io.ErrClosedPipe
	}
	stream := p.stream
	p.mu.Unlock()

	if stream == nil {
		return nil
	}
	// Drain outside p.mu so stop(true) on cancel, barge-in, or exit can flush
	// and kill the playback stream immediately.
	return stream.Drain(ctx)
}

func (p *playbackHandle) stop(flush bool) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	stream := p.stream
	p.stream = nil
	p.mu.Unlock()

	if stream != nil {
		if flush {
			_ = stream.Flush()
		}
		_ = stream.Close()
	}
}

// Client manages a single Voice Mode CLI WebSocket session, push-to-talk
// capture lifecycle, generation-fenced audio playback, and deterministic
// audio device release.
type Client struct {
	cfg       Config
	audio     AudioProvider
	callbacks Callbacks

	writeMu sync.Mutex
	conn    *websocket.Conn

	mu               sync.Mutex
	connected        bool
	closed           bool
	micState         voiceproto.MicState
	sessionID        string
	epoch            uint64
	format           voiceproto.AudioFormat
	creditWindow     int
	idleTimeoutMs    int
	nextStreamID     uint32
	nextUtteranceSeq uint64
	activeCapture    *captureHandle
	activePlayback   *playbackHandle
	lastGeneration   uint64
	completedIDs     []string
	supersededIDs    []string

	runCtx    context.Context
	runCancel context.CancelFunc
	readDone  chan struct{}
	drainWg   sync.WaitGroup
}

// Connect dials the Voice Mode WebSocket endpoint, performs the v1
// session.hello -> session.ready handshake, sends initial active presence,
// and starts the background read loop.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.WSURL) == "" {
		return nil, errors.New("voiceclient: WSURL is required")
	}
	audio := cfg.Audio
	if audio == nil {
		audio = NewSystemAudioProvider()
	}
	format := cfg.Format
	if format.Encoding == "" {
		format = voiceproto.DefaultAudioFormat()
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("voiceclient: invalid audio format: %w", err)
	}
	creditWindow := cfg.RequestedCreditWindow
	if creditWindow <= 0 {
		creditWindow = voiceproto.DefaultCreditWindowFrames
	}
	if creditWindow < voiceproto.MinCreditWindowFrames || creditWindow > voiceproto.MaxCreditWindowFrames {
		return nil, fmt.Errorf("voiceclient: requested credit window %d out of range [%d,%d]",
			creditWindow, voiceproto.MinCreditWindowFrames, voiceproto.MaxCreditWindowFrames)
	}
	handshakeTimeout := cfg.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultHandshakeTimeout
	}
	writeTimeout := cfg.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = defaultWriteTimeout
	}
	drainTimeout := cfg.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = defaultDrainTimeout
	}
	cfg.Format = format
	cfg.RequestedCreditWindow = creditWindow
	cfg.HandshakeTimeout = handshakeTimeout
	cfg.WriteTimeout = writeTimeout
	cfg.DrainTimeout = drainTimeout

	headers := http.Header{}
	if cfg.BearerToken != "" {
		headers.Set("Authorization", "Bearer "+cfg.BearerToken)
	}
	if cfg.ApplyHeaders != nil {
		if err := cfg.ApplyHeaders(headers); err != nil {
			return nil, fmt.Errorf("voiceclient: apply transport headers: %w", err)
		}
	}

	var dialer websocket.Dialer
	if cfg.Dialer != nil {
		dialer = *cfg.Dialer
	} else {
		dialer = *websocket.DefaultDialer
	}
	if len(dialer.Subprotocols) == 0 {
		dialer.Subprotocols = []string{VoiceSubprotocol}
		if cfg.TimeZone != "" {
			dialer.Subprotocols = []string{voiceproto.SubprotocolV1FeedTimeZone, VoiceSubprotocol}
		}
	}
	conn, resp, err := dialer.DialContext(ctx, cfg.WSURL, headers)
	if err != nil {
		return nil, parseUpgradeError(resp, err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	conn.SetReadLimit(MaxWSFrameBytes)

	runCtx, runCancel := context.WithCancel(context.Background())
	c := &Client{
		cfg:          cfg,
		audio:        audio,
		callbacks:    cfg.Callbacks,
		conn:         conn,
		connected:    true,
		micState:     voiceproto.MicStateOff,
		format:       format,
		creditWindow: creditWindow,
		runCtx:       runCtx,
		runCancel:    runCancel,
		readDone:     make(chan struct{}),
	}

	// Send session.hello and await session.ready before starting the read loop.
	hello := voiceproto.SessionHelloMessage{
		V:                     voiceproto.ProtocolVersion,
		Type:                  voiceproto.TypeSessionHello,
		SessionID:             cfg.SessionID,
		ClientKind:            voiceproto.ClientKindCLI,
		Audio:                 format,
		RequestedCreditWindow: creditWindow,
		Cursor:                cfg.Cursor,
	}
	hello = hello.WithNegotiatedTimeZone(conn.Subprotocol(), cfg.TimeZone)
	if err := c.writeControl(hello); err != nil {
		_ = conn.Close()
		runCancel()
		return nil, fmt.Errorf("voiceclient: send session.hello: %w", err)
	}

	ready, err := c.awaitSessionReady(ctx, handshakeTimeout)
	if err != nil {
		_ = conn.Close()
		runCancel()
		return nil, err
	}

	c.mu.Lock()
	c.sessionID = ready.SessionID
	c.epoch = ready.Epoch
	c.format = ready.Audio
	c.creditWindow = ready.CreditWindowFrames
	c.idleTimeoutMs = ready.IdleTimeoutMs
	c.mu.Unlock()

	// Report initial active presence with mic_off.
	_ = c.writeControl(voiceproto.ActivityUpdateMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeActivityUpdate,
		Epoch:      ready.Epoch,
		Presence:   voiceproto.PresenceActive,
		ActiveView: "cli",
		MicState:   voiceproto.MicStateOff,
	})

	if c.callbacks.OnReady != nil {
		c.callbacks.OnReady(ready)
	}
	if c.callbacks.OnStateChange != nil {
		c.callbacks.OnStateChange(voiceproto.MicStateOff, VisibleStateMicOff)
	}

	go c.readLoop()
	return c, nil
}

func parseUpgradeError(resp *http.Response, err error) error {
	if resp == nil {
		return &UpgradeError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	ue := &UpgradeError{
		StatusCode: resp.StatusCode,
		Err:        err,
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if readErr == nil && len(body) > 0 {
		var apiErr struct {
			Code    string `json:"code"`
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &apiErr) == nil {
			ue.Code = apiErr.Code
			if apiErr.Message != "" {
				ue.Message = apiErr.Message
			} else if apiErr.Error != "" {
				ue.Message = apiErr.Error
			}
		} else {
			ue.Message = strings.TrimSpace(string(body))
		}
	}
	return ue
}

func (c *Client) awaitSessionReady(ctx context.Context, timeout time.Duration) (voiceproto.SessionReadyMessage, error) {
	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = c.conn.SetReadDeadline(deadline)
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	mt, data, err := c.conn.ReadMessage()
	if err != nil {
		return voiceproto.SessionReadyMessage{}, fmt.Errorf("voiceclient: wait for session.ready: %w", err)
	}
	if mt != websocket.TextMessage {
		return voiceproto.SessionReadyMessage{}, fmt.Errorf("voiceclient: expected text session.ready, got ws message type %d", mt)
	}
	msg, err := voiceproto.UnmarshalMessage(data)
	if err != nil {
		return voiceproto.SessionReadyMessage{}, fmt.Errorf("voiceclient: decode session.ready: %w", err)
	}
	switch m := msg.(type) {
	case voiceproto.SessionReadyMessage:
		return m, nil
	case voiceproto.SessionErrorMessage:
		return voiceproto.SessionReadyMessage{}, fmt.Errorf("voiceclient: hub rejected session.hello (%s): %s", m.Code, m.Message)
	default:
		return voiceproto.SessionReadyMessage{}, fmt.Errorf("voiceclient: expected session.ready, got %s", msg.MessageType())
	}
}

// MicState returns the current v1 mic privacy state.
func (c *Client) MicState() voiceproto.MicState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.micState
}

// VisibleState returns the exact user-visible mic state label ("Mic off" or "Sending").
func (c *Client) VisibleState() string {
	return MicStateLabel(c.MicState())
}

// Connected reports whether the WebSocket transport is currently connected.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected && !c.closed
}

// SessionID returns the Hub-assigned session ID from session.ready.
func (c *Client) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// Epoch returns the Hub-assigned session ownership epoch.
func (c *Client) Epoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

// Format returns the negotiated v1 audio format.
func (c *Client) Format() voiceproto.AudioFormat {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.format
}

// PlaybackCursor returns a snapshot of the client's playback cursor for
// reconnect reconciliation.
func (c *Client) PlaybackCursor() voiceproto.PlaybackCursor {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := voiceproto.PlaybackCursor{
		LastAckedSeq:  -1,
		CommittedSeq:  -1,
		BufferedSeq:   -1,
		CompletedIDs:  append([]string(nil), c.completedIDs...),
		SupersededIDs: append([]string(nil), c.supersededIDs...),
	}
	if p := c.activePlayback; p != nil {
		p.mu.Lock()
		cur.PlaybackID = p.playbackID
		cur.Generation = p.generation
		cur.LastAckedSeq = p.lastAcked
		cur.CommittedSeq = p.lastAcked
		cur.BufferedSeq = p.lastAcked
		p.mu.Unlock()
	}
	return cur
}

// Done returns a channel that is closed when the client's read loop exits
// (either on Close or on transport disconnect).
func (c *Client) Done() <-chan struct{} {
	return c.readDone
}

// StartTalk begins a push-to-talk capture turn. It opens the microphone via
// AudioProvider, interrupts any active local playback, sends input.start and
// activity.update(sending), transitions visible state to "Sending", and
// streams binary PCM16 frames until StopTalk, CancelTalk, transport loss, or Close.
func (c *Client) StartTalk(ctx context.Context) error {
	c.mu.Lock()
	if !c.connected || c.closed {
		c.mu.Unlock()
		return ErrNotConnected
	}
	if c.activeCapture != nil {
		c.mu.Unlock()
		return ErrAlreadyTalking
	}
	format := c.format
	epoch := c.epoch
	prevPlayback := c.activePlayback
	c.activePlayback = nil
	c.mu.Unlock()

	// Interrupt any active playback locally and notify the Hub before capturing.
	if prevPlayback != nil {
		prevPlayback.stop(true)
		_ = c.writeControl(voiceproto.SessionCancelMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionCancel,
			Epoch:      epoch,
			Generation: prevPlayback.generation,
			PlaybackID: prevPlayback.playbackID,
			Reason:     "user_barge_in",
		})
	}

	capCtx, capCancel := context.WithCancel(c.runCtx)
	stream, err := c.audio.OpenCapture(capCtx, format)
	if err != nil {
		capCancel()
		if c.callbacks.OnAudioError != nil {
			c.callbacks.OnAudioError("capture", err)
		}
		return err
	}

	c.mu.Lock()
	if !c.connected || c.closed || c.activeCapture != nil {
		c.mu.Unlock()
		capCancel()
		_ = stream.Close()
		if !c.connected || c.closed {
			return ErrNotConnected
		}
		return ErrAlreadyTalking
	}
	c.nextStreamID++
	streamID := c.nextStreamID
	c.nextUtteranceSeq++
	utteranceID := fmt.Sprintf("utt-%s-%d", c.sessionID, c.nextUtteranceSeq)
	handle := &captureHandle{
		utteranceID: utteranceID,
		streamID:    streamID,
		stream:      stream,
		cancel:      capCancel,
		done:        make(chan struct{}),
	}
	c.activeCapture = handle
	c.micState = voiceproto.MicStateSending
	c.mu.Unlock()

	// Send input.start before any binary input frames.
	if err := c.writeControl(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       epoch,
		UtteranceID: utteranceID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       format,
	}); err != nil {
		c.abortCapture(handle)
		c.handleTransportLoss(err, false)
		return err
	}

	_ = c.writeControl(voiceproto.ActivityUpdateMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeActivityUpdate,
		Epoch:      epoch,
		Presence:   voiceproto.PresenceTalking,
		ActiveView: "cli",
		MicState:   voiceproto.MicStateSending,
	})

	if c.callbacks.OnStateChange != nil {
		c.callbacks.OnStateChange(voiceproto.MicStateSending, VisibleStateSending)
	}

	go c.captureLoop(capCtx, handle, epoch)
	return nil
}

// StopTalk stops an active push-to-talk turn, deterministically releases the
// capture device, transitions visible state to "Mic off", and commits the
// utterance with the given reason (defaults to InputEndRelease).
func (c *Client) StopTalk(reason voiceproto.InputEndReason) error {
	if reason == "" {
		reason = voiceproto.InputEndRelease
	}
	if reason == voiceproto.InputEndCancel || reason == voiceproto.InputEndTransportLost {
		return c.endTalk(voiceproto.InputDispositionDiscard, reason)
	}
	return c.endTalk(voiceproto.InputDispositionCommit, reason)
}

// CancelTalk cancels an active push-to-talk turn, deterministically releases
// the capture device, transitions visible state to "Mic off", and sends
// input.end with disposition="discard" and reason="cancel".
func (c *Client) CancelTalk() error {
	return c.endTalk(voiceproto.InputDispositionDiscard, voiceproto.InputEndCancel)
}

func (c *Client) endTalk(disposition voiceproto.InputDisposition, reason voiceproto.InputEndReason) error {
	c.mu.Lock()
	handle := c.activeCapture
	if handle == nil {
		c.mu.Unlock()
		return nil
	}
	c.activeCapture = nil
	wasConnected := c.connected && !c.closed
	epoch := c.epoch
	c.micState = voiceproto.MicStateOff
	c.mu.Unlock()

	// Stop the capture goroutine and release the microphone deterministically.
	handle.cancel()
	closeErr := handle.stream.Close()
	<-handle.done

	if c.callbacks.OnStateChange != nil {
		c.callbacks.OnStateChange(voiceproto.MicStateOff, VisibleStateMicOff)
	}

	if !wasConnected {
		// Transport was already lost: discard pending audio without sending.
		return closeErr
	}

	sendErr := c.writeControl(voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: handle.utteranceID,
		StreamID:    handle.streamID,
		Disposition: disposition,
		Reason:      reason,
	})
	if sendErr != nil {
		c.handleTransportLoss(sendErr, true)
		return sendErr
	}

	_ = c.writeControl(voiceproto.ActivityUpdateMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeActivityUpdate,
		Epoch:      epoch,
		Presence:   voiceproto.PresenceActive,
		ActiveView: "cli",
		MicState:   voiceproto.MicStateOff,
	})

	return closeErr
}

// abortCapture cleans up a captureHandle whose input.start failed before
// captureLoop was launched.
func (c *Client) abortCapture(handle *captureHandle) {
	c.mu.Lock()
	if c.activeCapture == handle {
		c.activeCapture = nil
	}
	c.micState = voiceproto.MicStateOff
	c.mu.Unlock()

	handle.cancel()
	_ = handle.stream.Close()
	close(handle.done)

	if c.callbacks.OnStateChange != nil {
		c.callbacks.OnStateChange(voiceproto.MicStateOff, VisibleStateMicOff)
	}
}

func (c *Client) captureLoop(ctx context.Context, handle *captureHandle, epoch uint64) {
	defer close(handle.done)
	var seq uint64
	for {
		pcm, err := handle.stream.ReadFrame(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return
			}
			if c.callbacks.OnAudioError != nil {
				c.callbacks.OnAudioError("capture", err)
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		if !c.Connected() {
			// Transport lost: discard pending outbound audio immediately.
			return
		}
		frame := voiceproto.AudioFrame{
			Version:    voiceproto.ProtocolVersion,
			Kind:       voiceproto.FrameKindInput,
			StreamID:   handle.streamID,
			Epoch:      epoch,
			Generation: 0,
			Sequence:   seq,
			Payload:    pcm,
		}
		seq++
		raw, err := voiceproto.EncodeAudioFrame(frame)
		if err != nil {
			if c.callbacks.OnAudioError != nil {
				c.callbacks.OnAudioError("encode", err)
			}
			return
		}
		if err := c.writeBinary(raw); err != nil {
			c.handleTransportLoss(err, false)
			return
		}
	}
}

// CancelPlayback immediately flushes and releases the local playback device
// and notifies the Hub with session.cancel for the active playback generation.
func (c *Client) CancelPlayback(reason string) error {
	if reason == "" {
		reason = "user_cancel"
	}
	c.mu.Lock()
	pb := c.activePlayback
	c.activePlayback = nil
	epoch := c.epoch
	connected := c.connected && !c.closed
	c.mu.Unlock()

	if pb == nil {
		return nil
	}
	pb.stop(true)
	if !connected {
		return nil
	}
	return c.writeControl(voiceproto.SessionCancelMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionCancel,
		Epoch:      epoch,
		Generation: pb.generation,
		PlaybackID: pb.playbackID,
		Reason:     reason,
	})
}

// SelectCard sends card.action(action="selected") for a reply card.
func (c *Client) SelectCard(messageID string) error {
	return c.sendCardAction(messageID, voiceproto.CardActionSelected)
}

// DismissCard sends card.action(action="dismissed") for a reply card.
func (c *Client) DismissCard(messageID string) error {
	return c.sendCardAction(messageID, voiceproto.CardActionDismissed)
}

func (c *Client) sendCardAction(messageID string, action voiceproto.CardActionKind) error {
	c.mu.Lock()
	connected := c.connected && !c.closed
	epoch := c.epoch
	c.mu.Unlock()
	if !connected {
		return ErrNotConnected
	}
	return c.writeControl(voiceproto.CardActionMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeCardAction,
		Epoch:     epoch,
		MessageID: messageID,
		Action:    action,
	})
}

// Close cleanly terminates the session, stops any active capture or playback,
// deterministically releases all audio devices, sends session.close(client_exit)
// when connected, and waits for background goroutines to exit. Close is idempotent.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		<-c.readDone
		return nil
	}
	c.closed = true
	wasConnected := c.connected
	c.connected = false
	epoch := c.epoch
	capHandle := c.activeCapture
	c.activeCapture = nil
	pbHandle := c.activePlayback
	c.activePlayback = nil
	wasSending := c.micState != voiceproto.MicStateOff
	c.micState = voiceproto.MicStateOff
	c.mu.Unlock()

	// Cancel session context first so any blocked I/O unwinds.
	c.runCancel()

	// Deterministically release capture device and join capture goroutine.
	if capHandle != nil {
		capHandle.cancel()
		_ = capHandle.stream.Close()
		<-capHandle.done
	}

	// Deterministically flush and release playback device.
	if pbHandle != nil {
		pbHandle.stop(true)
	}

	if wasSending && c.callbacks.OnStateChange != nil {
		c.callbacks.OnStateChange(voiceproto.MicStateOff, VisibleStateMicOff)
	}

	// Best-effort protocol close before closing the underlying WebSocket.
	if wasConnected {
		_ = c.writeControl(voiceproto.SessionCloseMessage{
			V:      voiceproto.ProtocolVersion,
			Type:   voiceproto.TypeSessionClose,
			Epoch:  epoch,
			Code:   voiceproto.CloseCodeClientExit,
			Reason: "cli_exit",
		})
		c.writeMu.Lock()
		_ = c.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "client_exit"),
			time.Now().Add(time.Second),
		)
		c.writeMu.Unlock()
	}

	err := c.conn.Close()
	<-c.readDone
	c.drainWg.Wait()
	return err
}

func (c *Client) handleTransportLoss(cause error, waitCapture bool) {
	c.mu.Lock()
	if !c.connected || c.closed {
		c.mu.Unlock()
		return
	}
	c.connected = false
	capHandle := c.activeCapture
	c.activeCapture = nil
	pbHandle := c.activePlayback
	c.activePlayback = nil
	wasSending := c.micState != voiceproto.MicStateOff
	c.micState = voiceproto.MicStateOff
	c.mu.Unlock()

	// Immediately release audio devices and discard any pending outbound audio.
	if capHandle != nil {
		capHandle.cancel()
		_ = capHandle.stream.Close()
		if waitCapture {
			<-capHandle.done
		}
	}
	if pbHandle != nil {
		pbHandle.stop(true)
	}
	_ = c.conn.Close()

	if wasSending && c.callbacks.OnStateChange != nil {
		c.callbacks.OnStateChange(voiceproto.MicStateOff, VisibleStateMicOff)
	}
	if c.callbacks.OnTransportLost != nil {
		c.callbacks.OnTransportLost(cause)
	}
}

func (c *Client) readLoop() {
	defer close(c.readDone)
	for {
		mt, data, err := c.conn.ReadMessage()
		if err != nil {
			c.handleTransportLoss(classifyCloseError(err), true)
			return
		}
		switch mt {
		case websocket.TextMessage:
			c.handleControlFrame(data)
		case websocket.BinaryMessage:
			c.handleBinaryFrame(data)
		}
	}
}

func classifyCloseError(err error) error {
	var ce *websocket.CloseError
	if !errors.As(err, &ce) {
		return err
	}
	switch ce.Code {
	case CloseCodeExperimentDisabled:
		return fmt.Errorf("voice mode disabled mid-session (close %d): %w", ce.Code, err)
	case CloseCodeAuthExpired:
		return fmt.Errorf("session expired or revoked (close %d; run 'scion login' to re-authenticate): %w", ce.Code, err)
	case CloseCodeAccountSuspended:
		return fmt.Errorf("account suspended or no longer active (close %d): %w", ce.Code, err)
	default:
		return err
	}
}

func appendBoundedID(ids []string, id string) []string {
	ids = append(ids, id)
	if len(ids) > MaxCursorIDs {
		ids = ids[len(ids)-MaxCursorIDs:]
	}
	return ids
}

func (c *Client) handleControlFrame(data []byte) {
	msg, err := voiceproto.UnmarshalMessage(data)
	if err != nil {
		if c.callbacks.OnSessionError != nil {
			c.callbacks.OnSessionError(voiceproto.SessionErrorMessage{
				V:           voiceproto.ProtocolVersion,
				Type:        voiceproto.TypeSessionError,
				Code:        voiceproto.ErrCodeInvalidMessage,
				Message:     err.Error(),
				Recoverable: true,
			})
		}
		return
	}

	switch m := msg.(type) {
	case voiceproto.ToolResultMessage:
		if c.callbacks.OnToolResult != nil {
			c.callbacks.OnToolResult(m)
		}
	case voiceproto.ReplyCardMessage:
		if c.callbacks.OnReplyCard != nil {
			c.callbacks.OnReplyCard(m)
		}
		// Acknowledge card display separately from playback completion.
		_ = c.sendCardAction(m.MessageID, voiceproto.CardActionDisplayed)
	case voiceproto.CaptionUpdateMessage:
		if c.callbacks.OnCaption != nil {
			c.callbacks.OnCaption(m)
		}
	case voiceproto.PlaybackStartMessage:
		c.handlePlaybackStart(m)
	case voiceproto.PlaybackEndMessage:
		c.handlePlaybackEnd(m)
	case voiceproto.SessionErrorMessage:
		if c.callbacks.OnSessionError != nil {
			c.callbacks.OnSessionError(m)
		}
	case voiceproto.SessionCloseMessage:
		if c.callbacks.OnSessionClose != nil {
			c.callbacks.OnSessionClose(m)
		}
		c.handleTransportLoss(fmt.Errorf("session closed by hub (%s): %s", m.Code, m.Reason), true)
	}
}

func (c *Client) handlePlaybackStart(m voiceproto.PlaybackStartMessage) {
	c.mu.Lock()
	if m.Epoch != c.epoch || m.Generation <= c.lastGeneration {
		// Fence stale epoch or stale playback generation.
		c.mu.Unlock()
		return
	}
	prev := c.activePlayback
	c.activePlayback = nil
	c.lastGeneration = m.Generation
	if prev != nil {
		c.supersededIDs = appendBoundedID(c.supersededIDs, prev.playbackID)
	}
	c.mu.Unlock()

	if prev != nil {
		prev.stop(true)
	}

	stream, err := c.audio.OpenPlayback(c.runCtx, m.Audio)
	if err != nil {
		// Clear stream explicitly so even a non-nil/typed-nil interface
		// returned alongside an error degrades cleanly without panicking.
		stream = nil
		// Degrade gracefully when playback hardware is unsupported/missing:
		// cards and captions continue to work while audio output is skipped.
		if c.callbacks.OnAudioError != nil {
			c.callbacks.OnAudioError("playback", err)
		}
	}

	pb := &playbackHandle{
		playbackID:  m.PlaybackID,
		streamID:    m.StreamID,
		generation:  m.Generation,
		startSeq:    m.StartSeq,
		lastAcked:   m.StartSeq - 1,
		lastSentSeq: -1,
		stream:      stream,
	}

	c.mu.Lock()
	if !c.connected || c.closed || c.lastGeneration != m.Generation {
		c.mu.Unlock()
		pb.stop(true)
		return
	}
	c.activePlayback = pb
	c.mu.Unlock()

	if c.callbacks.OnPlaybackStart != nil {
		c.callbacks.OnPlaybackStart(m)
	}
}

func (c *Client) handlePlaybackEnd(m voiceproto.PlaybackEndMessage) {
	c.mu.Lock()
	if m.Epoch != c.epoch {
		c.mu.Unlock()
		return
	}
	pb := c.activePlayback
	if pb == nil || pb.playbackID != m.PlaybackID || pb.generation != m.Generation {
		c.mu.Unlock()
		return
	}

	if m.Reason == voiceproto.PlaybackEndCancelled || m.Reason == voiceproto.PlaybackEndError {
		c.activePlayback = nil
		c.mu.Unlock()
		pb.stop(true)
		if c.callbacks.OnPlaybackEnd != nil {
			c.callbacks.OnPlaybackEnd(m)
		}
		return
	}

	// Reason == PlaybackEndGenerated: drain the playback stream gracefully and
	// acknowledge completion only once rendering finishes.
	pb.mu.Lock()
	pb.endReceived = true
	pb.endReason = m.Reason
	pb.lastSentSeq = m.LastSentSeq
	startDrain := !pb.completed && !pb.draining && !pb.closed && pb.lastAcked >= m.LastSentSeq
	if startDrain {
		pb.draining = true
		c.drainWg.Add(1)
	}
	lastAcked := pb.lastAcked
	epoch := c.epoch
	pb.mu.Unlock()
	c.mu.Unlock()

	if startDrain {
		go c.finishPlaybackDrain(pb, epoch, lastAcked)
	}

	if c.callbacks.OnPlaybackEnd != nil {
		c.callbacks.OnPlaybackEnd(m)
	}
}

func (c *Client) finishPlaybackDrain(pb *playbackHandle, epoch uint64, seq int64) {
	defer c.drainWg.Done()

	drainCtx, cancel := context.WithTimeout(c.runCtx, c.cfg.DrainTimeout)
	defer cancel()

	err := pb.drain(drainCtx)

	c.mu.Lock()
	pb.mu.Lock()
	sendCompleted := err == nil && !pb.closed && !pb.completed && c.connected && !c.closed && c.activePlayback == pb
	if sendCompleted {
		pb.completed = true
		pb.closed = true
		pb.stream = nil
		c.activePlayback = nil
		c.completedIDs = appendBoundedID(c.completedIDs, pb.playbackID)
	} else if c.activePlayback == pb {
		c.activePlayback = nil
	}
	pb.mu.Unlock()
	c.mu.Unlock()

	if sendCompleted {
		_ = c.writeControl(voiceproto.PlaybackAckMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypePlaybackAck,
			Epoch:      epoch,
			PlaybackID: pb.playbackID,
			Generation: pb.generation,
			Seq:        seq,
			Status:     voiceproto.PlaybackAckCompleted,
		})
		return
	}

	pb.stop(true)
	if err != nil && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, context.Canceled) {
		if c.callbacks.OnAudioError != nil {
			c.callbacks.OnAudioError("playback", err)
		}
	}
}

func (c *Client) handleBinaryFrame(data []byte) {
	frame, err := voiceproto.DecodeAudioFrame(data)
	if err != nil {
		return
	}
	if frame.Kind != voiceproto.FrameKindPlayback {
		return
	}

	c.mu.Lock()
	if frame.Epoch != c.epoch {
		c.mu.Unlock()
		return
	}
	pb := c.activePlayback
	if pb == nil || pb.generation != frame.Generation || pb.streamID != frame.StreamID {
		// Drop stale or unmatched generation frames silently.
		c.mu.Unlock()
		return
	}
	epoch := c.epoch
	c.mu.Unlock()

	seq := int64(frame.Sequence)
	if err := pb.writeFrame(c.runCtx, seq, frame.Payload); err != nil {
		if c.callbacks.OnAudioError != nil {
			c.callbacks.OnAudioError("playback", err)
		}
		return
	}

	// Acknowledge rendered frame and grant 1 credit to advance bounded pacing.
	_ = c.writeControl(voiceproto.PlaybackAckMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypePlaybackAck,
		Epoch:       epoch,
		PlaybackID:  pb.playbackID,
		Generation:  pb.generation,
		Seq:         seq,
		Status:      voiceproto.PlaybackAckProgress,
		CreditGrant: 1,
	})

	// Check if playback.end(generated) was already received and this frame
	// finished the stream.
	c.mu.Lock()
	pb.mu.Lock()
	startDrain := !pb.completed && !pb.draining && !pb.closed && !c.closed &&
		pb.endReceived && pb.endReason == voiceproto.PlaybackEndGenerated && pb.lastAcked >= pb.lastSentSeq
	if startDrain {
		pb.draining = true
		c.drainWg.Add(1)
	}
	pb.mu.Unlock()
	c.mu.Unlock()

	if startDrain {
		go c.finishPlaybackDrain(pb, epoch, seq)
	}
}

func (c *Client) writeControl(msg voiceproto.Message) error {
	raw, err := voiceproto.MarshalMessage(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.cfg.WriteTimeout))
	return c.conn.WriteMessage(websocket.TextMessage, raw)
}

func (c *Client) writeBinary(raw []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.cfg.WriteTimeout))
	return c.conn.WriteMessage(websocket.BinaryMessage, raw)
}
