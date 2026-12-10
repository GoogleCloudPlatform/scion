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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
)

// ControlChannelConfig holds configuration for the control channel.
type ControlChannelConfig struct {
	// PingInterval is how often to send pings to connected brokers.
	PingInterval time.Duration
	// PongWait is how long to wait for a pong response.
	PongWait time.Duration
	// WriteWait is the timeout for writing messages.
	WriteWait time.Duration
	// MaxMessageSize is the maximum message size in bytes.
	MaxMessageSize int64
	// RequestTimeout is the timeout for tunneled HTTP requests.
	RequestTimeout time.Duration
	// ShutdownCallbackTimeout bounds how long Shutdown waits for in-flight
	// onDisconnect callbacks to complete. Zero uses defaultShutdownCallbackTimeout.
	ShutdownCallbackTimeout time.Duration
	// Debug enables verbose logging.
	Debug bool
}

// defaultShutdownCallbackTimeout bounds how long Shutdown waits for in-flight
// onDisconnect callbacks started before Shutdown to finish.
const defaultShutdownCallbackTimeout = 5 * time.Second

// requestTimeout is the bound on one tunneled request: RequestTimeout, or
// the hub-to-broker request limit (brokerRequestTimeout) when it is unset.
func (c ControlChannelConfig) requestTimeout() time.Duration {
	if c.RequestTimeout == 0 {
		return brokerRequestTimeout
	}
	return c.RequestTimeout
}

// shutdownCallbackTimeout is the bound on waiting for in-flight onDisconnect
// callbacks during Shutdown.
func (c ControlChannelConfig) shutdownCallbackTimeout() time.Duration {
	if c.ShutdownCallbackTimeout <= 0 {
		return defaultShutdownCallbackTimeout
	}
	return c.ShutdownCallbackTimeout
}

// DefaultControlChannelConfig returns the default control channel configuration.
func DefaultControlChannelConfig() ControlChannelConfig {
	return ControlChannelConfig{
		PingInterval:   30 * time.Second,
		PongWait:       60 * time.Second,
		WriteWait:      10 * time.Second,
		MaxMessageSize: 1024 * 1024, // 1MB — must be large enough to carry RemoteCreateAgentRequest payloads (see issue #165)
		RequestTimeout: brokerRequestTimeout,
		Debug:          false,
	}
}

// ControlChannelManager manages WebSocket connections from Runtime Brokers.
type ControlChannelManager struct {
	connections  map[string]*BrokerConnection // brokerID -> connection
	mu           sync.RWMutex
	config       ControlChannelConfig
	log          *slog.Logger
	upgrader     websocket.Upgrader
	onDisconnect func(brokerID, sessionID string)
	disconnectWG sync.WaitGroup

	// closed is set by Shutdown. HandleUpgrade refuses new connections
	// once it is set, so a broker that reconnects while the hub shuts down
	// does not start connect work that races the store close
	// (ptone/scion#4869).
	closed bool

	// Test hooks, nil in production (ptone/scion#5869). HandleUpgrade calls
	// beforeConnectedWrite with the new connection right before it writes
	// the connected message, beforePublish after that write and before it
	// takes the lock to publish, and afterPublish right after the publish,
	// before the connection's handler starts.
	beforeConnectedWrite func(*wsprotocol.Connection)
	beforePublish        func()
	afterPublish         func(brokerID string)
}

// errControlChannelClosed is returned by HandleUpgrade once Shutdown has
// run. HandleUpgrade has already answered the request when it returns it.
var errControlChannelClosed = errors.New("control channel is shut down")

// NewControlChannelManager creates a new control channel manager.
func NewControlChannelManager(config ControlChannelConfig, log *slog.Logger) *ControlChannelManager {
	return &ControlChannelManager{
		connections: make(map[string]*BrokerConnection),
		config:      config,
		log:         log,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin: func(r *http.Request) bool {
				// Auth is already verified by middleware
				return true
			},
		},
	}
}

// SetOnDisconnect sets a callback that is invoked when a broker disconnects.
// The callback is called asynchronously after the connection is removed and
// receives the sessionID of the connection that dropped, so the handler can
// compare-and-clear affinity (avoiding the flap clobber race).
func (m *ControlChannelManager) SetOnDisconnect(fn func(brokerID, sessionID string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.onDisconnect = fn
}

// BrokerConnection represents an active control channel connection to a Runtime Broker.
type BrokerConnection struct {
	brokerID  string
	sessionID string
	conn      *wsprotocol.Connection
	config    ControlChannelConfig
	log       *slog.Logger

	// Pending requests waiting for responses
	pendingRequests map[string]chan *wsprotocol.ResponseEnvelope
	pendingMu       sync.RWMutex

	// Active streams (for PTY, events, etc.)
	streams   map[string]*StreamProxy
	streamsMu sync.RWMutex
	closed    bool // guarded by streamsMu; once true OpenStream refuses new streams

	// Test hook, nil in production (ptone/scion#5873). Close calls it once
	// after draining streams and releasing streamsMu, right before closing conn.
	beforeConnClose func()

	// Connection state
	connectedAt time.Time
	lastPingAt  time.Time
	lastPongAt  time.Time

	// Cancellation
	ctx    context.Context
	cancel context.CancelFunc
}

// StreamOutputLimit is the most broker output, in bytes, a StreamProxy holds
// for its reader. The control-channel read loop hands frames to the stream
// without blocking; if the reader (the PTY client) falls this far behind,
// the stream is closed with ClosePTYTryAgainLater instead of stalling every
// other stream and tunneled request on the same broker connection. The queue
// only grows while the client WebSocket write is slower than the agent's
// output, so 8 MiB absorbs large output bursts (e.g. cat of a big file) on a
// slow link while keeping per-stream memory bounded.
const StreamOutputLimit = 8 << 20

// Close reason the Hub sends when a stream's reader falls behind.
const closeReasonSlowConsumer = "slow_consumer"

// errStreamClosed and errStreamOverflow are returned by StreamProxy.Write.
var (
	errStreamClosed   = errors.New("stream closed")
	errStreamOverflow = errors.New("stream output buffer full")
)

// StreamProxy represents a multiplexed stream over the control channel.
type StreamProxy struct {
	streamID   string
	streamType string
	agentID    string
	closeCh    chan struct{}
	closed     bool
	closeErr   *StreamClosedError // set once under closeMu, before closeCh is closed
	closeMu    sync.Mutex

	// Output frames not yet returned by Read, guarded by closeMu. queued is
	// their total size in bytes and never exceeds limit.
	queue  [][]byte
	queued int
	limit  int
	// notify has capacity 1; Write signals it after queueing a frame.
	notify chan struct{}

	// owner is the control channel connection the stream was opened on, set
	// by BrokerConnection.OpenStream. A stream id is valid only on that
	// connection, so per-stream writes (data, resize, close) go to owner and
	// never to the broker's current connection: after a reconnect that
	// would be a session that never had the stream (ptone/scion#5869). nil
	// for a proxy built directly with NewStreamProxy.
	owner *BrokerConnection
}

// StreamClosedError is returned by StreamProxy.Read once the stream has been
// closed and all buffered data has been drained. Code is the WebSocket close
// code (see pkg/wsprotocol/pty_close.go) that describes why the stream ended.
type StreamClosedError struct {
	Code   int
	Reason string
}

func (e *StreamClosedError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("stream closed (code %d)", e.Code)
	}
	return fmt.Sprintf("stream closed (code %d): %s", e.Code, e.Reason)
}

// NewStreamProxy creates a new stream proxy.
func NewStreamProxy(streamID, streamType, agentID string) *StreamProxy {
	return &StreamProxy{
		streamID:   streamID,
		streamType: streamType,
		agentID:    agentID,
		closeCh:    make(chan struct{}),
		limit:      StreamOutputLimit,
		notify:     make(chan struct{}, 1),
	}
}

// Write queues data for Read. It never blocks: it returns errStreamOverflow
// if queueing data would exceed the stream's output limit, and
// errStreamClosed once the stream is closed. Empty frames carry no output
// and are skipped.
func (s *StreamProxy) Write(data []byte) error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return errStreamClosed
	}
	if len(data) == 0 {
		return nil
	}
	if s.queued+len(data) > s.limit {
		return errStreamOverflow
	}
	s.queue = append(s.queue, data)
	s.queued += len(data)
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

// Read reads data from the stream. Once the stream is closed, Read first
// returns any frames that were delivered before the close, then returns the
// stream's *StreamClosedError.
func (s *StreamProxy) Read(ctx context.Context) ([]byte, error) {
	for {
		s.closeMu.Lock()
		if len(s.queue) > 0 {
			// Frames queued before a close are still returned first, so the
			// final output (e.g. tmux's "[detached]") is not lost and
			// precedes the close code.
			data := s.queue[0]
			s.queue[0] = nil
			s.queue = s.queue[1:]
			s.queued -= len(data)
			s.closeMu.Unlock()
			return data, nil
		}
		if s.closed {
			err := s.closeErr
			s.closeMu.Unlock()
			return nil, err
		}
		s.closeMu.Unlock()

		select {
		case <-s.notify:
		case <-s.closeCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// closeError returns the error recorded by CloseWith, or nil if the stream
// is still open. It returns error, not *StreamClosedError, so the nil case
// is not a typed nil.
func (s *StreamProxy) closeError() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closeErr == nil {
		return nil
	}
	return s.closeErr
}

// Close closes the stream as a normal closure (1000). It is equivalent to
// CloseWith(1000, "").
func (s *StreamProxy) Close() {
	s.CloseWith(wsprotocol.ClosePTYNormal, "")
}

// CloseWith closes the stream, recording code and reason as the cause that
// Read reports. Only the first close takes effect.
func (s *StreamProxy) CloseWith(code int, reason string) {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.closeLocked(code, reason)
}

// closeDiscarding closes the stream like CloseWith and also drops any queued
// output, so Read reports the close at once and the memory is released. It
// is used when the reader fell behind, where the queued output is already
// incomplete.
func (s *StreamProxy) closeDiscarding(code int, reason string) {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.closeLocked(code, reason)
	s.queue = nil
	s.queued = 0
}

func (s *StreamProxy) closeLocked(code int, reason string) {
	if !s.closed {
		s.closed = true
		s.closeErr = &StreamClosedError{Code: code, Reason: reason}
		close(s.closeCh)
	}
}

// HandleUpgrade upgrades an HTTP connection to a WebSocket control channel.
// It returns the sessionID generated for the new connection so the caller can
// claim broker affinity for this exact session.
func (m *ControlChannelManager) HandleUpgrade(w http.ResponseWriter, r *http.Request, brokerID string) (string, error) {
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		http.Error(w, "hub is shutting down", http.StatusServiceUnavailable)
		return "", errControlChannelClosed
	}

	conn, err := m.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return "", fmt.Errorf("websocket upgrade failed: %w", err)
	}

	wsConn := wsprotocol.NewConnection(conn, wsprotocol.ConnectionConfig{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		PingInterval:    m.config.PingInterval,
		PongWait:        m.config.PongWait,
		WriteWait:       m.config.WriteWait,
		MaxMessageSize:  m.config.MaxMessageSize,
	})

	ctx, cancel := context.WithCancel(context.Background())
	sessionID := uuid.New().String()

	brokerConn := &BrokerConnection{
		brokerID:        brokerID,
		sessionID:       sessionID,
		conn:            wsConn,
		config:          m.config,
		log:             m.log,
		pendingRequests: make(map[string]chan *wsprotocol.ResponseEnvelope),
		streams:         make(map[string]*StreamProxy),
		connectedAt:     time.Now(),
		ctx:             ctx,
		cancel:          cancel,
	}

	// Send the connected message before the connection is published or its
	// handler starts. Until it is published nothing else can write on it, so
	// connected is always the first frame of the session: a by-ID writer
	// (OpenStream, TunnelRequest) reaches this connection only afterwards.
	// The broker's handshake rejects any other first frame, drops the socket
	// and is marked offline until it reconnects (ptone/scion#5869).
	m.mu.RLock()
	closed = m.closed
	m.mu.RUnlock()
	if closed {
		// Shutdown ran during the upgrade: refuse before telling the broker
		// it is connected.
		cancel()
		_ = conn.Close()
		return "", errControlChannelClosed
	}
	if m.beforeConnectedWrite != nil {
		m.beforeConnectedWrite(wsConn)
	}
	connectedMsg := wsprotocol.NewConnectedMessage(brokerID, sessionID, int(m.config.PingInterval.Milliseconds()))
	if err := wsConn.WriteJSON(connectedMsg); err != nil {
		// Nothing was published, so a still-registered older connection of
		// this broker stays in place and no disconnect is reported.
		m.log.Error("Failed to send connected message", "brokerID", brokerID, "error", err)
		brokerConn.Close()
		return "", err
	}
	if m.beforePublish != nil {
		m.beforePublish()
	}

	// Register the connection
	m.mu.Lock()
	if m.closed {
		// Shutdown ran after the connected message: it no longer sees this
		// connection, so close it here.
		m.mu.Unlock()
		brokerConn.Close()
		return "", errControlChannelClosed
	}
	existing := m.connections[brokerID]
	m.connections[brokerID] = brokerConn
	m.mu.Unlock()
	if m.afterPublish != nil {
		m.afterPublish(brokerID)
	}

	m.log.Info("Broker control channel connected", "brokerID", brokerID, "sessionID", sessionID)

	// Start message handler
	go m.handleConnection(brokerConn)

	if existing != nil {
		// Close the replaced session outside m.mu and after starting the new
		// connection's handler so a slow or blocked close on the old socket
		// cannot hold the manager lock or stall the new session.
		existing.Close()
	}

	return sessionID, nil
}

// handleConnection handles messages from a connected broker.
func (m *ControlChannelManager) handleConnection(hc *BrokerConnection) {
	defer func() {
		hc.Close()
		m.removeConnection(hc.brokerID, hc.sessionID)
		m.log.Info("Broker control channel disconnected", "brokerID", hc.brokerID, "sessionID", hc.sessionID)
	}()

	// Set up pong handler
	hc.conn.SetPongHandler(func(appData string) error {
		hc.lastPongAt = time.Now()
		if err := hc.conn.SetReadDeadline(time.Now().Add(m.config.PongWait)); err != nil {
			return err
		}
		return nil
	})

	// Start ping ticker
	go m.pingLoop(hc)

	// Set initial read deadline
	if err := hc.conn.SetReadDeadline(time.Now().Add(m.config.PongWait)); err != nil {
		m.log.Error("Failed to set read deadline", "brokerID", hc.brokerID, "error", err)
		return
	}

	for {
		select {
		case <-hc.ctx.Done():
			return
		default:
		}

		_, data, err := hc.conn.ReadMessage()
		if err != nil {
			if wsprotocol.IsUnexpectedCloseError(err, wsprotocol.CloseGoingAway, wsprotocol.CloseNormalClosure) {
				m.log.Error("Control channel read error", "brokerID", hc.brokerID, "error", err)
			}
			return
		}

		if err := m.handleMessage(hc, data); err != nil {
			m.log.Error("Control channel message handling error", "brokerID", hc.brokerID, "error", err)
		}
	}
}

// handleMessage processes a single message from a broker.
func (m *ControlChannelManager) handleMessage(hc *BrokerConnection, data []byte) error {
	env, err := wsprotocol.ParseEnvelope(data)
	if err != nil {
		return fmt.Errorf("failed to parse message: %w", err)
	}

	switch env.Type {
	case wsprotocol.TypeConnect:
		// Client sent connect message after we already sent connected.
		// This is expected - just acknowledge we received it.
		var msg wsprotocol.ConnectMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			m.log.Warn("Failed to parse connect message", "brokerID", hc.brokerID, "error", err)
			return nil
		}

		if m.config.Debug {
			m.log.Debug("Received connect message from broker (already connected)",
				"brokerID", hc.brokerID,
				"project_ids", msg.Projects,
				"version", msg.Version)
		}
		return nil
	case wsprotocol.TypeResponse:
		return m.handleResponse(hc, data)
	case wsprotocol.TypeStream:
		return m.handleStreamData(hc, data)
	case wsprotocol.TypeStreamClose:
		return m.handleStreamClose(hc, data)
	case wsprotocol.TypeEvent:
		return m.handleEvent(hc, data)
	case wsprotocol.TypePong:
		hc.lastPongAt = time.Now()
		return nil
	default:
		if m.config.Debug {
			m.log.Debug("Unknown message type from broker", "brokerID", hc.brokerID, "type", env.Type)
		}
		return nil
	}
}

// handleResponse processes a response message from a broker.
func (m *ControlChannelManager) handleResponse(hc *BrokerConnection, data []byte) error {
	var resp wsprotocol.ResponseEnvelope
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("failed to parse response: %w", err)
	}

	hc.pendingMu.RLock()
	ch, ok := hc.pendingRequests[resp.RequestID]
	hc.pendingMu.RUnlock()

	if !ok {
		if m.config.Debug {
			m.log.Debug("Response for unknown request", "requestID", resp.RequestID)
		}
		return nil
	}

	select {
	case ch <- &resp:
	default:
		m.log.Warn("Response channel full", "requestID", resp.RequestID)
	}

	return nil
}

// handleStreamData processes stream data from a broker.
func (m *ControlChannelManager) handleStreamData(hc *BrokerConnection, data []byte) error {
	var frame wsprotocol.StreamFrame
	if err := json.Unmarshal(data, &frame); err != nil {
		return fmt.Errorf("failed to parse stream frame: %w", err)
	}

	hc.streamsMu.RLock()
	stream, ok := hc.streams[frame.StreamID]
	hc.streamsMu.RUnlock()

	if !ok {
		if m.config.Debug {
			m.log.Debug("Data for unknown stream", "streamID", frame.StreamID)
		}
		return nil
	}

	// Write never blocks, so one slow reader cannot stall this read loop and
	// with it every other stream and tunneled request on the connection.
	switch err := stream.Write(frame.Data); {
	case errors.Is(err, errStreamOverflow):
		m.log.Warn("Control channel stream reader fell behind; closing stream",
			"brokerID", hc.brokerID, "streamID", frame.StreamID, "limitBytes", stream.limit)
		hc.closeSlowStream(frame.StreamID, stream)
	case errors.Is(err, errStreamClosed):
		// The reader is gone and the stream is being torn down.
	}
	return nil
}

// closeSlowStream closes a stream whose reader fell behind with
// ClosePTYTryAgainLater, and tells the broker so it stops sending. The broker
// write runs in its own goroutine so the read loop never waits on it.
func (hc *BrokerConnection) closeSlowStream(streamID string, stream *StreamProxy) {
	hc.streamsMu.Lock()
	if hc.streams[streamID] == stream {
		delete(hc.streams, streamID)
	}
	hc.streamsMu.Unlock()

	stream.closeDiscarding(wsprotocol.ClosePTYTryAgainLater, closeReasonSlowConsumer)

	closeMsg := wsprotocol.NewStreamCloseMessage(streamID, closeReasonSlowConsumer, wsprotocol.ClosePTYTryAgainLater)
	go func() {
		if err := hc.conn.WriteJSON(closeMsg); err != nil && hc.log != nil {
			hc.log.Debug("Failed to send stream close to broker", "streamID", streamID, "error", err)
		}
	}()
}

// handleStreamClose processes a stream close message.
func (m *ControlChannelManager) handleStreamClose(hc *BrokerConnection, data []byte) error {
	var close wsprotocol.StreamCloseMessage
	if err := json.Unmarshal(data, &close); err != nil {
		return fmt.Errorf("failed to parse stream close: %w", err)
	}

	hc.streamsMu.Lock()
	stream, ok := hc.streams[close.StreamID]
	if ok {
		delete(hc.streams, close.StreamID)
	}
	hc.streamsMu.Unlock()

	code := wsprotocol.MapBrokerStreamCloseCode(close.Code)
	if stream != nil {
		// The broker's reason reaches the client's close frame: only a
		// fixed protocol token is passed on.
		stream.CloseWith(code, relayableStreamCloseReason("runtime_broker", code, close.Reason))
	}

	if m.config.Debug {
		m.log.Debug("Control channel stream closed", "streamID", close.StreamID,
			"brokerCode", close.Code, "code", code, "reason", close.Reason)
	}

	return nil
}

// handleEvent processes an event message from a broker.
func (m *ControlChannelManager) handleEvent(hc *BrokerConnection, data []byte) error {
	var event wsprotocol.EventMessage
	if err := json.Unmarshal(data, &event); err != nil {
		return fmt.Errorf("failed to parse event: %w", err)
	}

	switch event.Event {
	case wsprotocol.EventHeartbeat:
		// Update last activity time
		hc.lastPongAt = time.Now()
		if m.config.Debug {
			m.log.Debug("Control channel heartbeat from broker", "brokerID", hc.brokerID)
		}
	case wsprotocol.EventAgentStatus:
		// TODO: Forward to interested clients
		if m.config.Debug {
			m.log.Debug("Agent status update via control channel", "brokerID", hc.brokerID)
		}
	default:
		if m.config.Debug {
			m.log.Debug("Unknown control channel event", "brokerID", hc.brokerID, "event", event.Event)
		}
	}

	return nil
}

// pingLoop sends periodic pings to keep the connection alive.
// A failed ping means the connection is lost: close it so handleConnection
// unblocks from ReadMessage immediately instead of stalling until PongWait.
func (m *ControlChannelManager) pingLoop(hc *BrokerConnection) {
	ticker := time.NewTicker(m.config.PingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-hc.ctx.Done():
			return
		case <-ticker.C:
			hc.lastPingAt = time.Now()
			if err := hc.conn.WritePing(); err != nil {
				m.log.Error("Failed to ping broker; closing control channel", "brokerID", hc.brokerID, "error", err)
				hc.Close()
				return
			}
		}
	}
}

// removeConnection removes a broker connection from the manager. It only
// removes (and fires onDisconnect for) the entry if it is still THIS session:
// when a broker flaps, HandleUpgrade replaces the map entry with a newer
// session, and the older connection's teardown must not drop the live socket or
// stamp a spurious disconnect for the session that already moved on.
func (m *ControlChannelManager) removeConnection(brokerID, sessionID string) {
	m.mu.Lock()
	cur, ok := m.connections[brokerID]
	existed := ok && cur.sessionID == sessionID
	if existed {
		delete(m.connections, brokerID)
	}
	cb := m.onDisconnect
	if cb != nil && existed {
		// Register on disconnectWG under m.mu so Shutdown's wait cannot
		// race with Add after Shutdown clears m.onDisconnect.
		m.disconnectWG.Add(1)
	}
	m.mu.Unlock()

	if cb != nil && existed {
		go func() {
			defer m.disconnectWG.Done()
			cb(brokerID, sessionID)
		}()
	}
}

// GetConnection returns the connection for a broker, or nil if not connected.
func (m *ControlChannelManager) GetConnection(brokerID string) *BrokerConnection {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.connections[brokerID]
}

// IsConnected returns true if the broker has an active control channel.
func (m *ControlChannelManager) IsConnected(brokerID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.connections[brokerID]
	return ok
}

// TunnelRequest sends an HTTP request through the control channel.
func (m *ControlChannelManager) TunnelRequest(ctx context.Context, brokerID string, req *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	ctx, span := tracer.Start(ctx, "hub.controlchannel.tunnel")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.broker.id", brokerID),
		attribute.String("scion.request.method", req.Method),
	)

	// Inject trace context into the request envelope headers for cross-component propagation.
	if req.Headers == nil {
		req.Headers = make(map[string]string)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(req.Headers))

	hc := m.GetConnection(brokerID)
	if hc == nil {
		err := fmt.Errorf("broker %s not connected: %w", brokerID, errStartBrokerNotConnected)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	resp, err := hc.TunnelRequest(ctx, req)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return resp, err
}

// OpenStream opens a new multiplexed stream to a broker.
func (m *ControlChannelManager) OpenStream(ctx context.Context, brokerID, streamType, agentID, projectID string, cols, rows int) (*StreamProxy, error) {
	hc := m.GetConnection(brokerID)
	if hc == nil {
		return nil, fmt.Errorf("broker %s not connected", brokerID)
	}

	return hc.OpenStream(ctx, streamType, agentID, projectID, cols, rows)
}

// ListConnectedBrokers returns a list of currently connected broker IDs.
func (m *ControlChannelManager) ListConnectedBrokers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	brokers := make([]string, 0, len(m.connections))
	for brokerID := range m.connections {
		brokers = append(brokers, brokerID)
	}
	return brokers
}

// Disconnect closes and removes any active control-channel connection for
// brokerID (for example when the broker is deregistered).
func (m *ControlChannelManager) Disconnect(brokerID string) {
	m.mu.Lock()
	conn, ok := m.connections[brokerID]
	if ok {
		delete(m.connections, brokerID)
	}
	m.mu.Unlock()
	if ok {
		conn.Close()
	}
}

// Shutdown closes all connections and stops the manager.
func (m *ControlChannelManager) Shutdown() {
	m.mu.Lock()
	// Disable disconnect callbacks during shutdown to prevent
	// async callbacks from accessing resources (e.g. database)
	// that may be closed after shutdown completes.
	m.onDisconnect = nil
	m.closed = true
	conns := make(map[string]*BrokerConnection, len(m.connections))
	for k, v := range m.connections {
		conns[k] = v
	}
	for brokerID := range m.connections {
		delete(m.connections, brokerID)
	}
	m.mu.Unlock()

	for _, conn := range conns {
		conn.Close()
	}

	m.waitDisconnectCallbacks()
}

// waitDisconnectCallbacks waits (bounded) for any in-flight onDisconnect
// callbacks launched before Shutdown to finish.
func (m *ControlChannelManager) waitDisconnectCallbacks() {
	done := make(chan struct{})
	go func() {
		m.disconnectWG.Wait()
		close(done)
	}()

	timeout := m.config.shutdownCallbackTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		if m.log != nil {
			m.log.Warn("Control channel shutdown timed out waiting for disconnect callbacks", "timeout", timeout)
		}
	}
}

// BrokerConnection methods

// TunnelRequest sends an HTTP request through the control channel and waits for a response.
func (hc *BrokerConnection) TunnelRequest(ctx context.Context, req *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	// Generate request ID if not set
	if req.RequestID == "" {
		req.RequestID = uuid.New().String()
	}

	// Create response channel
	respCh := make(chan *wsprotocol.ResponseEnvelope, 1)

	hc.pendingMu.Lock()
	hc.pendingRequests[req.RequestID] = respCh
	hc.pendingMu.Unlock()

	defer func() {
		hc.pendingMu.Lock()
		delete(hc.pendingRequests, req.RequestID)
		hc.pendingMu.Unlock()
	}()

	// Send the request
	if err := hc.conn.WriteJSON(req); err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	// Wait for response with timeout
	timeout := hc.config.requestTimeout()

	select {
	case resp := <-respCh:
		return resp, nil
	case <-ctx.Done():
		// The caller (e.g. the original HTTP request) gave up. Tell the
		// broker so it can abort the in-flight request instead of running
		// it to completion after nobody is listening for the result — see
		// ptone/scion#1886.
		hc.sendCancel(req.RequestID)
		return nil, ctx.Err()
	case <-time.After(timeout):
		// We gave up waiting past our own dispatch timeout. Tell the broker
		// for the same reason as above.
		hc.sendCancel(req.RequestID)
		return nil, &brokerTransportError{msg: fmt.Sprintf("request timeout after %v", timeout), sentinel: errBrokerResponseTimeout}
	case <-hc.ctx.Done():
		return nil, &brokerTransportError{msg: "connection closed", sentinel: errBrokerConnectionLost}
	}
}

// sendCancel best-effort notifies the broker that the Hub has given up
// waiting for the response to requestID, so the broker can abort the
// in-flight request. A write failure here doesn't change the outcome
// already decided for TunnelRequest's caller, and an old broker that
// doesn't understand the "cancel" message type just ignores it (see
// ControlChannelClient.handleMessage's default case), so this is
// backward compatible.
func (hc *BrokerConnection) sendCancel(requestID string) {
	if err := hc.conn.WriteJSON(wsprotocol.NewCancelMessage(requestID)); err != nil && hc.log != nil {
		hc.log.Debug("Failed to send cancel for tunneled request", "requestID", requestID, "error", err)
	}
}

// OpenStream opens a new multiplexed stream.
func (hc *BrokerConnection) OpenStream(ctx context.Context, streamType, agentID, projectID string, cols, rows int) (*StreamProxy, error) {
	streamID := uuid.New().String()
	stream := NewStreamProxy(streamID, streamType, agentID)
	stream.owner = hc

	hc.streamsMu.Lock()
	if hc.closed {
		hc.streamsMu.Unlock()
		return nil, fmt.Errorf("failed to open stream: %w", errBrokerConnectionLost)
	}
	hc.streams[streamID] = stream
	hc.streamsMu.Unlock()

	// Send stream open message
	openMsg := wsprotocol.NewStreamOpenMessage(streamID, streamType, agentID, projectID, cols, rows)
	if err := hc.conn.WriteJSON(openMsg); err != nil {
		hc.streamsMu.Lock()
		delete(hc.streams, streamID)
		hc.streamsMu.Unlock()
		return nil, fmt.Errorf("failed to open stream: %w", err)
	}

	return stream, nil
}

// SendStreamData sends data on an existing stream.
func (hc *BrokerConnection) SendStreamData(streamID string, data []byte) error {
	frame := wsprotocol.NewStreamFrame(streamID, data)
	return hc.conn.WriteJSON(frame)
}

// CloseStream closes a stream.
func (hc *BrokerConnection) CloseStream(streamID, reason string) error {
	hc.streamsMu.Lock()
	stream, ok := hc.streams[streamID]
	if ok {
		delete(hc.streams, streamID)
	}
	hc.streamsMu.Unlock()

	if stream != nil {
		stream.Close()
	}

	closeMsg := wsprotocol.NewStreamCloseMessage(streamID, reason, 0)
	return hc.conn.WriteJSON(closeMsg)
}

// ResizeStream sends a resize message for a stream.
func (hc *BrokerConnection) ResizeStream(streamID string, cols, rows int) error {
	resizeMsg := wsprotocol.NewStreamResizeMessage(streamID, cols, rows)
	return hc.conn.WriteJSON(resizeMsg)
}

// Close closes the broker connection.
func (hc *BrokerConnection) Close() {
	if hc.cancel != nil {
		hc.cancel()
	}

	// Close all streams. The control channel is gone, so every stream ends
	// with 4503: the broker may come back, and a reconnect may succeed.
	hc.streamsMu.Lock()
	wasClosed := hc.closed
	hc.closed = true
	for _, stream := range hc.streams {
		stream.CloseWith(wsprotocol.ClosePTYUpstreamUnavailable, wsprotocol.CloseReasonBrokerDisconnected)
	}
	hc.streams = make(map[string]*StreamProxy)
	hc.streamsMu.Unlock()

	// Drop all pending requests. We deliberately do NOT close the response
	// channels here: doing so races with handleResponse trying to send on
	// them (send-on-closed panic), and would also cause TunnelRequest's
	// `case resp := <-respCh` to unblock with a nil response and return it
	// as a success. TunnelRequest already observes hc.ctx.Done() (cancelled
	// by hc.cancel() above), which is the correct unblock path.
	hc.pendingMu.Lock()
	hc.pendingRequests = make(map[string]chan *wsprotocol.ResponseEnvelope)
	hc.pendingMu.Unlock()

	// Close WebSocket connection
	if !wasClosed && hc.beforeConnClose != nil {
		hc.beforeConnClose()
	}
	if hc.conn != nil {
		_ = hc.conn.Close()
	}
}

// GetSessionID returns the session ID.
func (hc *BrokerConnection) GetSessionID() string {
	return hc.sessionID
}

// GetBrokerID returns the broker ID.
func (hc *BrokerConnection) GetBrokerID() string {
	return hc.brokerID
}

// GetConnectedAt returns when the connection was established.
func (hc *BrokerConnection) GetConnectedAt() time.Time {
	return hc.connectedAt
}
