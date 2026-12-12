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

package runtimebroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// ControlChannelConfig holds configuration for the control channel client.
type ControlChannelConfig struct {
	// HubEndpoint is the base URL of the Hub API.
	HubEndpoint string
	// HostID is the unique identifier for this runtime broker.
	BrokerID string
	// SecretKey is the HMAC secret key for authentication.
	SecretKey []byte
	// Version is the runtime broker version string.
	Version string
	// Projects is a list of project IDs this broker serves.
	Projects []string

	// ReconnectBackoff configuration
	ReconnectInitial    time.Duration
	ReconnectMax        time.Duration
	ReconnectMultiplier float64

	// Connection timeouts
	PingInterval time.Duration
	PongWait     time.Duration
	WriteWait    time.Duration

	// Debug enables verbose logging.
	Debug bool

	// TransportSource provides OIDC tokens for transport-layer auth (IAP).
	TransportSource transportauth.TokenSource
	// TransportMode controls which HTTP header carries the transport token.
	TransportMode transportauth.HeaderMode

	// OnConnectionStateChange is called when the control channel connects
	// or disconnects. connected=true after a successful handshake,
	// connected=false when the WebSocket drops.
	OnConnectionStateChange func(connected bool)
}

// DefaultControlChannelConfig returns the default configuration.
func DefaultControlChannelConfig() ControlChannelConfig {
	return ControlChannelConfig{
		ReconnectInitial:    1 * time.Second,
		ReconnectMax:        60 * time.Second,
		ReconnectMultiplier: 2.0,
		PingInterval:        30 * time.Second,
		PongWait:            60 * time.Second,
		WriteWait:           10 * time.Second,
		Debug:               false,
	}
}

// AgentLookupResult holds the result of looking up an agent for PTY attachment.
type AgentLookupResult struct {
	ContainerID string // Container/pod ID
	RunID       string // Live container scion.run_id label (empty if unset)
	AgentID     string // Live container agent_id label (empty if unset)
	RuntimeName string // Runtime that owns the agent (e.g., "docker", "kubernetes")
	ExecUser    string // Container user for exec/attach (e.g., "scion" or "root" for rootless Podman)
	Namespace   string // Kubernetes namespace (empty for non-k8s runtimes)

	// Phase is the container runtime's OWN lifecycle phase at lookup time
	// (e.g. "running", "stopped", "created" — see api.AgentInfo.Phase),
	// read directly from the runtime's listing (Server.rawRuntimePhase).
	// This is deliberately NOT agent.Manager's merged phase (which overlays
	// agent-info.json and can lag the runtime's actual state — see
	// pkg/agent/list.go): callers like classifyAttachEnd that need to know
	// whether a container is definitively running right now would get a
	// false answer from that overlay. Empty when the runtime's listing
	// doesn't include this container at lookup time, or the re-list itself
	// failed — callers must treat that as unknown, not stopped.
	Phase string

	// Runtime is the live instance that actually produced this match — the
	// default runtime, or the matched auxiliary runtime — so a caller can
	// ask it capability questions (e.g. scionrt.HasAttachSupport) instead of
	// branching on RuntimeName's type-name string. Set on every match path
	// in Server.LookupAgent.
	Runtime scionrt.Runtime

	// K8sConfig and K8sClientset are set for kubernetes agents so that
	// PTY handlers can use the Go client (remotecommand) instead of
	// shelling out to kubectl (which may not be in PATH or may lack auth).
	K8sConfig    *rest.Config
	K8sClientset kubernetes.Interface
}

// AgentLookup provides agent information for control channel operations.
type AgentLookup interface {
	// LookupContainerID returns the container ID for an agent by its slug/name.
	// projectID scopes the lookup to a specific project to prevent cross-project
	// collision when multiple agents share the same slug. Pass empty string
	// to fall back to name-only lookup (backward compat).
	LookupContainerID(ctx context.Context, slug, projectID string) (containerID string, err error)
	// LookupAgent returns detailed lookup info including the runtime that owns the agent.
	// projectID scopes the lookup to a specific project (same semantics as LookupContainerID).
	LookupAgent(ctx context.Context, slug, projectID string) (*AgentLookupResult, error)
	// RuntimeCommand returns the container runtime command (e.g., "docker", "container").
	RuntimeCommand() string
}

const defaultMaxConcurrentDispatches = 20

// ControlChannelClient manages the WebSocket connection to the Hub.
type ControlChannelClient struct {
	config ControlChannelConfig
	// conn is written only by doConnect on the connect goroutine, under mu;
	// readers on other goroutines must copy it under mu.
	conn           *wsprotocol.Connection
	handlers       http.Handler // Reuse existing HTTP handlers
	agentLookup    AgentLookup  // For looking up agent container IDs
	connectionName string       // identifies which HubConnection this belongs to
	log            *slog.Logger
	streams        map[string]*StreamHandler
	streamMu       sync.RWMutex

	// dispatchSem limits concurrent async request dispatches to prevent
	// unbounded goroutine growth under load.
	dispatchSem chan struct{}

	// cancels tracks the CancelFunc for each in-flight dispatched request,
	// keyed by RequestID, so a "cancel" message from the Hub (sent when it
	// gives up waiting past its own dispatch timeout, or the original
	// caller's request was itself cancelled) can abort the request's
	// context instead of letting it run to completion uncancellably.
	// Entries are added before the request waits for a dispatch slot and
	// removed when it finishes (see trackRequest).
	//
	// connCtxs holds a shared parent context per connection (also guarded by
	// cancelMu) so cancelRequestsForConn can cancel all queued and running
	// requests on a dropped connection atomically — otherwise cancelling a
	// running request before a queued one could release a dispatch slot and
	// let the queued request enter its handler before its cancel runs.
	cancels  map[string]*requestCancel
	connCtxs map[*wsprotocol.Connection]connContext
	cancelMu sync.Mutex

	// writePing sends one keepalive ping on conn. It is nil in production
	// (conn.WritePing is used); tests set it to simulate a failed write.
	writePing func(conn *wsprotocol.Connection) error

	// afterDial, when set, runs after a successful dial and before the
	// connection is stored. It is nil in production; tests set it to order a
	// Close against a dial that has just completed.
	afterDial func()

	// startPTYStream, when set, overrides handlePTYStream in handleStreamOpen.
	// It is nil in production; tests set it to exercise handleStreamOpen and
	// the production input queue without launching a container attach.
	startPTYStream func(handler *StreamHandler, cols, rows int)

	// Connection state
	connected   bool
	sessionID   string
	connectedAt time.Time
	// disconnectedSince is when the channel last stopped being connected:
	// the client's creation, or the last drop. It is zero while connected.
	// Guarded by mu.
	disconnectedSince time.Time
	// now is the clock of disconnectedSince and CommandPathState. It is nil
	// in production (time.Now); tests set it.
	now func() time.Time
	// transportRefusal is the hub's transport refusal of the last dial, or
	// nil when the last dial was not refused that way (cleared on a
	// successful handshake). Guarded by mu.
	transportRefusal *hubRefusalError
	mu               sync.RWMutex

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StreamHandler handles a multiplexed stream.
type StreamHandler struct {
	streamID   string
	streamType string
	slug       string
	projectID  string
	// conn is the control-channel connection on which this stream was opened.
	// Outbound stream data and close frames are written only to this
	// connection; if the client reconnects on a new connection, frames for
	// this stream are dropped instead of leaking to the new Hub session.
	conn     *wsprotocol.Connection
	dataCh   chan []byte
	resizeCh chan [2]int // [cols, rows]
	closeCh  chan struct{}
	closed   bool
	closeMu  sync.Mutex

	// input holds client input not yet taken from dataCh. It is set by
	// handleStreamOpen; handlers built directly (tests) feed dataCh instead.
	input *streamInputQueue
}

// StreamInputLimit is the most client input, in bytes, the broker holds for
// one stream before the PTY consumes it. Input is queued only while the
// write into the agent's terminal is blocked (the program in the session is
// not reading stdin fast enough), so the limit is sized well above any
// realistic paste: 4 MiB is about 200 times the 20 KB paste that already
// worked, more than a large source file, and four times the 1 MiB
// control-channel message cap. Exceeding it closes the stream with
// closeCodeInputOverflow; input is never dropped silently.
const StreamInputLimit = 4 << 20

// closeCodeInputOverflow (1009, "message too big") is the close code for a
// stream whose input exceeded StreamInputLimit. The Hub passes it through
// unchanged and clients classify it as terminal, so the client reports it
// instead of reconnecting and pasting again.
const closeCodeInputOverflow = 1009

// closeReasonInputOverflow is the close reason sent with
// closeCodeInputOverflow; the Hub relays it as a fixed protocol token.
const closeReasonInputOverflow = wsprotocol.CloseReasonInputOverflow

// streamInputQueue is a byte-bounded FIFO of input frames for one stream.
// The control-channel read loop pushes without blocking; run moves frames
// into the stream's dataCh in order. A frame counts against the limit until
// the consumer has taken it from dataCh.
type streamInputQueue struct {
	mu     sync.Mutex
	frames [][]byte
	queued int
	limit  int
	notify chan struct{} // capacity 1
}

func newStreamInputQueue(limit int) *streamInputQueue {
	return &streamInputQueue{limit: limit, notify: make(chan struct{}, 1)}
}

// push queues data. It reports false, queueing nothing, if data would take
// the queue over its limit.
func (q *streamInputQueue) push(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queued+len(data) > q.limit {
		return false
	}
	q.frames = append(q.frames, data)
	q.queued += len(data)
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

// run delivers queued frames to out, in order, until closeCh is closed.
func (q *streamInputQueue) run(out chan<- []byte, closeCh <-chan struct{}) {
	for {
		q.mu.Lock()
		var data []byte
		if len(q.frames) > 0 {
			data = q.frames[0]
		}
		q.mu.Unlock()

		if data == nil {
			select {
			case <-q.notify:
				continue
			case <-closeCh:
				q.discard()
				return
			}
		}

		select {
		case out <- data:
			q.mu.Lock()
			q.frames[0] = nil
			q.frames = q.frames[1:]
			q.queued -= len(data)
			q.mu.Unlock()
		case <-closeCh:
			q.discard()
			return
		}
	}
}

// discard drops any queued frames once the stream has closed.
func (q *streamInputQueue) discard() {
	q.mu.Lock()
	q.frames = nil
	q.queued = 0
	q.mu.Unlock()
}

// NewControlChannelClient creates a new control channel client.
// The connectionName identifies which HubConnection this control channel belongs to,
// enabling request routing to the correct hydrator in multi-hub mode.
func NewControlChannelClient(config ControlChannelConfig, handlers http.Handler, agentLookup AgentLookup, connectionName string, log *slog.Logger) *ControlChannelClient {
	return &ControlChannelClient{
		config:         config,
		handlers:       handlers,
		agentLookup:    agentLookup,
		connectionName: connectionName,
		log:            log,
		streams:        make(map[string]*StreamHandler),
		dispatchSem:    make(chan struct{}, defaultMaxConcurrentDispatches),
		cancels:        make(map[string]*requestCancel),
		// Not connected yet: the command path grace starts now.
		disconnectedSince: time.Now(),
	}
}

// Connect establishes the WebSocket connection to the Hub.
func (c *ControlChannelClient) Connect(ctx context.Context) error {
	// A hub URL the transport rule refuses never becomes valid by retrying,
	// so it ends Connect at once instead of entering the reconnect loop.
	if err := config.CheckHubTransport(c.config.HubEndpoint); err != nil {
		return fmt.Errorf("refusing to open the control channel: %w", err)
	}
	c.mu.Lock()
	if c.connected {
		c.mu.Unlock()
		return nil
	}
	c.ctx, c.cancel = context.WithCancel(ctx)
	c.mu.Unlock()

	return c.connectWithBackoff()
}

// connectWithBackoff attempts to connect with exponential backoff.
func (c *ControlChannelClient) connectWithBackoff() error {
	backoff := c.config.ReconnectInitial
	if backoff == 0 {
		backoff = 1 * time.Second
	}

	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		default:
		}

		if err := c.doConnect(); err != nil {
			// A connect that failed because the client was closed, or the
			// context passed to Connect was cancelled, is the ordinary end of
			// the loop, not a connection failure.
			if c.ctx.Err() != nil {
				c.log.Debug("Control channel connect ended: client closed or context cancelled", "error", err)
				return c.ctx.Err()
			}
			var refusal *hubRefusalError
			if errors.As(err, &refusal) && refusal.brokerDeregistered() {
				c.log.Error("Broker is deregistered on the Hub; stopping control channel reconnects. Re-register the broker to reconnect.",
					"broker_id", c.config.BrokerID, "status", refusal.Status, "error", err)
				return fmt.Errorf("%w: %w", errBrokerDeregistered, err)
			}
			if errors.As(err, &refusal) && refusal.transportPolicy() {
				c.log.Error(refusal.logMessage("control channel"),
					"reason", refusal.Reason, "setting", refusal.Setting, "status", refusal.Status, "retry_in", backoff)
			} else {
				c.log.Error("Control channel connection failed", "error", err, "retry_in", backoff)
			}

			select {
			case <-c.ctx.Done():
				return c.ctx.Err()
			case <-time.After(backoff):
			}

			// Increase backoff
			backoff = time.Duration(float64(backoff) * c.config.ReconnectMultiplier)
			if c.config.ReconnectMax > 0 && backoff > c.config.ReconnectMax {
				backoff = c.config.ReconnectMax
			}
			continue
		}

		// Successfully connected, run the message loop
		c.runMessageLoop()

		// Connection lost, try to reconnect
		if c.ctx.Err() == nil {
			c.log.Info("Control channel connection lost, reconnecting...")
			backoff = c.config.ReconnectInitial
			if backoff == 0 {
				backoff = 1 * time.Second
			}
		}
	}
}

// doConnect performs the actual WebSocket connection.
func (c *ControlChannelClient) doConnect() error {
	// Build WebSocket URL
	wsURL, err := c.buildWebSocketURL()
	if err != nil {
		return fmt.Errorf("invalid hub endpoint: %w", err)
	}

	// Build signed headers for authentication
	headers, err := c.buildAuthHeaders()
	if err != nil {
		return fmt.Errorf("failed to build auth headers: %w", err)
	}

	// Connect. gorilla/websocket's Dialer returns a non-nil *http.Response on
	// handshake failure (e.g. 401/403), and the application is responsible
	// for closing resp.Body in that case — otherwise the transport holds the
	// connection open and leaks the file descriptor. Read the first bytes of
	// the body (the hub's JSON error, parsed into a *hubRefusalError), drain
	// the rest and close it before returning the error.
	//
	// Use DialWithConfig so the broker's read limit matches the hub's write
	// limit. The default 64KB was too small for RemoteCreateAgentRequest
	// payloads that include InlineConfig, resolved env/secrets, and a JWT
	// (see issue #165). 1MB aligns with the hub-side MaxMessageSize.
	connCfg := wsprotocol.DefaultConnectionConfig()
	connCfg.MaxMessageSize = 1024 * 1024 // 1MB
	conn, resp, err := wsprotocol.DialWithConfig(c.ctx, wsURL, headers, connCfg)
	if err != nil {
		if resp != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, hubRefusalBodyLimit))
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			refusal := parseHubRefusal(resp.StatusCode, body)
			c.setTransportRefusal(refusal)
			if refusal != nil {
				return fmt.Errorf("websocket dial failed (status %d): %w: %w", resp.StatusCode, err, refusal)
			}
			return fmt.Errorf("websocket dial failed (status %d): %w", resp.StatusCode, err)
		}
		return fmt.Errorf("websocket dial failed: %w", err)
	}
	if c.afterDial != nil {
		c.afterDial()
	}

	// Close, SendStreamData and CloseStream read c.conn under c.mu from other
	// goroutines. Close also cancels c.ctx under c.mu before it reads c.conn,
	// so checking c.ctx and storing conn under c.mu here means either Close
	// sees conn and closes it, or this sees the cancellation: a connect that
	// completes after Close never sends the connect message, so no session is
	// registered for a closed client.
	c.mu.Lock()
	if err := c.ctx.Err(); err != nil {
		c.mu.Unlock()
		_ = conn.Close()
		return err
	}
	c.conn = conn
	c.mu.Unlock()

	// Send connect message
	connectMsg := wsprotocol.NewConnectMessage(c.config.BrokerID, c.config.Version, c.config.Projects)
	if err := conn.WriteJSON(connectMsg); err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to send connect message: %w", err)
	}

	// Wait for connected response
	if err := c.waitForConnected(); err != nil {
		_ = conn.Close()
		return fmt.Errorf("connection handshake failed: %w", err)
	}

	// Mark connected only after the full handshake succeeds and the client
	// has not been closed in the meantime, so that IsConnected() and the
	// state-change callback reflect reality.
	c.mu.Lock()
	if err := c.ctx.Err(); err != nil {
		c.conn = nil
		c.mu.Unlock()
		_ = conn.Close()
		return err
	}
	c.connected = true
	c.connectedAt = time.Now()
	c.disconnectedSince = time.Time{}
	c.transportRefusal = nil
	cb := c.config.OnConnectionStateChange
	c.mu.Unlock()
	if cb != nil {
		cb(true)
	}

	c.log.Info("Connected to Hub control channel", "sessionID", c.sessionID)
	return nil
}

// setTransportRefusal records refusal as the last dial's transport refusal
// when it is one, and clears the record otherwise.
func (c *ControlChannelClient) setTransportRefusal(refusal *hubRefusalError) {
	if !refusal.transportPolicy() {
		refusal = nil
	}
	c.mu.Lock()
	c.transportRefusal = refusal
	c.mu.Unlock()
}

// commandPathGrace is how long a control channel may be not connected
// before CommandPathState reports it unhealthy: the first dial plus the
// longest reconnect backoff (ReconnectMax, 60s), so a broker that is
// starting or reconnecting normally is not reported as failing.
const commandPathGrace = 90 * time.Second

// clock returns the current time from c.now, or time.Now.
func (c *ControlChannelClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// CommandPathState reports whether the hub can send commands to this broker
// over the control channel, as a fixed broker health value:
//
//   - api.BrokerHealthHealthy: connected (the handshake completed);
//   - api.BrokerHealthUnhealthy: the last dial was refused by the hub's
//     transport policy, or the channel has not been connected for longer
//     than commandPathGrace;
//   - api.BrokerHealthUnknown: not connected, within the grace (starting
//     or reconnecting).
func (c *ControlChannelClient) CommandPathState() string {
	c.mu.RLock()
	connected, refused, since := c.connected, c.transportRefusal != nil, c.disconnectedSince
	c.mu.RUnlock()
	switch {
	case connected:
		return api.BrokerHealthHealthy
	case refused:
		return api.BrokerHealthUnhealthy
	case !since.IsZero() && c.clock().Sub(since) > commandPathGrace:
		return api.BrokerHealthUnhealthy
	default:
		return api.BrokerHealthUnknown
	}
}

// TransportRefused reports whether the last dial was refused by the hub's
// transport policy (until a later dial completes the handshake or is
// refused otherwise).
func (c *ControlChannelClient) TransportRefused() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.transportRefusal != nil
}

// buildWebSocketURL constructs the WebSocket URL from the Hub endpoint.
// The endpoint must pass config.CheckHubTransport: the channel carries
// agent secrets, so a plaintext (ws) URL is built only for a loopback hub,
// and any other scheme is refused instead of being mapped to ws.
func (c *ControlChannelClient) buildWebSocketURL() (string, error) {
	if err := config.CheckHubTransport(c.config.HubEndpoint); err != nil {
		return "", fmt.Errorf("refusing to open the control channel: %w", err)
	}
	u, err := url.Parse(c.config.HubEndpoint)
	if err != nil {
		return "", err
	}

	// Convert http(s) to ws(s)
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	default: // http or ws on a loopback host (CheckHubTransport)
		u.Scheme = "ws"
	}

	u.Path = "/api/v1/runtime-brokers/connect"
	return u.String(), nil
}

// buildAuthHeaders creates the HMAC-signed headers for authentication.
func (c *ControlChannelClient) buildAuthHeaders() (http.Header, error) {
	return brokerUpgradeHeaders(c.config.HubEndpoint, "/api/v1/runtime-brokers/connect", c.config.BrokerID, c.config.SecretKey, c.config.TransportSource, c.config.TransportMode)
}

// brokerUpgradeHeaders returns the headers a broker presents on a WebSocket
// upgrade to path on the hub: the HMAC signature for a GET of that path
// (only the broker id when there is no secret, proxy-auth mode) and the
// transport-layer OIDC credential, if any. The control channel and the
// conduit dialer both use it.
func brokerUpgradeHeaders(hubEndpoint, path, brokerID string, secretKey []byte, src transportauth.TokenSource, mode transportauth.HeaderMode) (http.Header, error) {
	headers := http.Header{}

	if len(secretKey) == 0 {
		headers.Set("X-Scion-Broker-ID", brokerID)
		// Still apply transport auth even without HMAC (proxy-auth mode)
		if src != nil {
			if err := transportauth.ApplyHeaders(headers, src, mode); err != nil {
				return nil, fmt.Errorf("failed to apply transport auth headers: %w", err)
			}
		}
		return headers, nil
	}

	// Build a dummy request for signing
	u, err := url.Parse(hubEndpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid hub endpoint: %w", err)
	}
	u.Path = path

	req, err := http.NewRequest("GET", u.String(), nil)
	if err != nil {
		return nil, err
	}

	// Apply HMAC auth using the HMACAuth type
	hmacAuth := &apiclient.HMACAuth{
		BrokerID:  brokerID,
		SecretKey: secretKey,
	}
	if err := hmacAuth.ApplyAuth(req); err != nil {
		return nil, fmt.Errorf("failed to apply HMAC auth: %w", err)
	}

	// Copy the signed headers
	for key := range req.Header {
		headers.Set(key, req.Header.Get(key))
	}

	// Transport-layer OIDC for IAP-protected hubs
	if src != nil {
		if err := transportauth.ApplyHeaders(headers, src, mode); err != nil {
			return nil, fmt.Errorf("failed to apply transport auth headers: %w", err)
		}
	}

	return headers, nil
}

// waitForConnected waits for the connected response from the Hub.
func (c *ControlChannelClient) waitForConnected() error {
	// Set read deadline for handshake
	if err := c.conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}

	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return fmt.Errorf("failed to read connected message: %w", err)
	}

	env, err := wsprotocol.ParseEnvelope(data)
	if err != nil {
		return fmt.Errorf("failed to parse message: %w", err)
	}

	if env.Type != wsprotocol.TypeConnected {
		return fmt.Errorf("expected connected message, got %s", env.Type)
	}

	var connected wsprotocol.ConnectedMessage
	if err := json.Unmarshal(data, &connected); err != nil {
		return fmt.Errorf("failed to parse connected message: %w", err)
	}

	// SessionID() reads sessionID under c.mu from other goroutines.
	c.mu.Lock()
	c.sessionID = connected.SessionID
	c.mu.Unlock()

	// Update ping interval if specified by Hub
	if connected.PingIntervalMs > 0 {
		c.config.PingInterval = time.Duration(connected.PingIntervalMs) * time.Millisecond
	}

	// Clear read deadline
	return c.conn.SetReadDeadline(time.Time{})
}

// runMessageLoop processes incoming messages on the current connection
// until it fails. On return the connection is closed and its ping loop has
// exited, so a reconnect never leaves the previous connection or its ping
// loop behind.
func (c *ControlChannelClient) runMessageLoop() {
	conn := c.conn
	// Always mark disconnected on exit — including !c.addTracked(),
	// <-c.ctx.Done(), and read/deadline errors — so IsConnected,
	// CommandPathState, OnConnectionStateChange, and open streams never leak.
	defer c.markDisconnected()

	// If Close has started, it would not wait for a new ping loop, so close
	// the connection and return instead of starting one.
	if !c.addTracked() {
		_ = conn.Close()
		return
	}
	// Start the ping loop for this connection only. loopDone tells it to
	// exit once this read loop is over; pingDone reports that it has.
	loopDone := make(chan struct{})
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		c.pingLoop(conn, loopDone)
	}()
	defer func() {
		c.cancelRequestsForConn(conn)
		close(loopDone)
		// Close is idempotent, so this is safe when the ping loop already
		// closed the connection after a failed write.
		_ = conn.Close()
		<-pingDone
	}()

	// Set pong handler
	conn.SetPongHandler(func(appData string) error {
		return conn.SetReadDeadline(time.Now().Add(c.config.PongWait))
	})

	// Set initial read deadline
	if err := conn.SetReadDeadline(time.Now().Add(c.config.PongWait)); err != nil {
		c.log.Error("Failed to set read deadline", "error", err)
		return
	}

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		_, data, err := conn.ReadMessage()
		if err != nil {
			if wsprotocol.IsUnexpectedCloseError(err, wsprotocol.CloseGoingAway, wsprotocol.CloseNormalClosure) {
				c.log.Error("Control channel read error", "error", err)
			}
			return
		}

		if err := c.handleMessage(data); err != nil {
			c.log.Error("Control channel message handling error", "error", err)
		}
	}
}

// pingLoop sends periodic pings on conn to keep it alive, until done is
// closed or the client is closed. When a ping write fails, the connection is
// treated as lost: pingLoop closes it, which makes the read loop return at
// once and starts the reconnect, instead of leaving the channel half open
// until a read deadline expires.
func (c *ControlChannelClient) pingLoop(conn *wsprotocol.Connection, done <-chan struct{}) {
	defer c.wg.Done()

	ticker := time.NewTicker(c.config.PingInterval)
	defer ticker.Stop()

	writePing := c.writePing
	if writePing == nil {
		writePing = (*wsprotocol.Connection).WritePing
	}

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			if err := writePing(conn); err != nil {
				c.log.Error("Failed to ping Hub; closing control channel to reconnect", "error", err)
				_ = conn.Close()
				return
			}
		}
	}
}

// handleMessage processes a single incoming message.
func (c *ControlChannelClient) handleMessage(data []byte) error {
	env, err := wsprotocol.ParseEnvelope(data)
	if err != nil {
		return fmt.Errorf("failed to parse envelope: %w", err)
	}

	switch env.Type {
	case wsprotocol.TypeRequest:
		return c.handleRequest(data)
	case wsprotocol.TypeCancel:
		return c.handleCancel(data)
	case wsprotocol.TypeStreamOpen:
		return c.handleStreamOpen(data)
	case wsprotocol.TypeStream:
		return c.handleStreamData(data)
	case wsprotocol.TypeStreamClose:
		return c.handleStreamClose(data)
	case wsprotocol.TypeStreamResize:
		return c.handleStreamResize(data)
	case wsprotocol.TypePing:
		return c.conn.WriteJSON(wsprotocol.NewPongMessage())
	default:
		if c.config.Debug {
			c.log.Debug("Unknown control channel message type", "type", env.Type)
		}
		return nil
	}
}

// handleRequest parses the request envelope and dispatches it asynchronously
// so the message loop is never blocked by slow HTTP handlers (e.g. container
// creation that can take 60-90s). Without this, the single-threaded message
// loop cannot call ReadMessage while a handler is running, pong frames are
// never consumed, and the hub's PongWait expires — dropping the WebSocket.
func (c *ControlChannelClient) handleRequest(data []byte) error {
	var req wsprotocol.RequestEnvelope
	if err := json.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("failed to parse request: %w", err)
	}

	if c.config.Debug {
		c.log.Debug("Control channel request", "method", req.Method, "path", req.Path)
	}

	conn := c.conn
	// If Close has started, it would not wait for this request: drop it
	// without registering a cancel or starting a goroutine.
	if !c.addTracked() {
		return nil
	}
	// Register the request's cancel synchronously, on the read loop, before
	// the dispatch goroutine starts. The read loop handles frames in order,
	// so a "cancel" frame the Hub sends for this RequestID always finds it,
	// including while the request is still queued for a dispatch slot
	// (ptone/scion#2877). Tagging it with conn also lets runMessageLoop's
	// teardown cancel it if the connection drops (ptone/scion#3044).
	ctx, connCtx, done := c.trackRequestWithConnCtx(req.RequestID, conn)
	go c.runRequest(ctx, connCtx, done, conn, req)
	return nil
}

// dispatchRequest registers req's cancel and runs it. It is used only by
// tests, which call it directly without going through the read loop; when
// run as a goroutine its registration is therefore asynchronous, unlike
// handleRequest's, which registers on the read loop before starting
// runRequest. The caller must have called c.wg.Add(1).
func (c *ControlChannelClient) dispatchRequest(conn *wsprotocol.Connection, req wsprotocol.RequestEnvelope) {
	ctx, connCtx, done := c.trackRequestWithConnCtx(req.RequestID, conn)
	c.runRequest(ctx, connCtx, done, conn, req)
}

// trackRequest derives the per-request cancellable context and registers its
// CancelFunc under requestID (tagged with conn), so a "cancel" message from
// the Hub — or teardown of conn when the control channel drops — can abort
// the request: while it is queued for a dispatch slot, or while its handler
// runs. Without this, a queued request keeps its place in the queue after
// nobody is waiting for it, and a handler keeps running for a caller that
// has gone. The handler decides what the cancel ends: a synchronous create's
// start, once begun, deliberately does not follow it (syncStart.bind,
// ptone/scion#4817); the hub ends such a start with a stop or delete of the
// agent.
//
// The returned done func unregisters and cancels the context; call it
// exactly once, when the request has finished.
func (c *ControlChannelClient) trackRequest(requestID string, conn *wsprotocol.Connection) (context.Context, func()) {
	ctx, _, done := c.trackRequestWithConnCtx(requestID, conn)
	return ctx, done
}

func (c *ControlChannelClient) trackRequestWithConnCtx(requestID string, conn *wsprotocol.Connection) (context.Context, context.Context, func()) {
	connCtx := c.connContext(conn)
	ctx, cancel := context.WithCancel(connCtx)
	entry := c.registerCancel(requestID, conn, cancel)
	return ctx, connCtx, func() {
		c.unregisterCancel(requestID, entry)
		cancel()
	}
}

// runRequest runs the HTTP handler for a tunneled request and sends the
// response back over the WebSocket. It acquires the dispatch semaphore to
// bound concurrency and releases it when done. ctx is the request's own
// context from trackRequest; connCtx is its per-connection parent context;
// done is called when runRequest returns.
//
// A request whose ctx or connCtx is cancelled before it obtains a dispatch
// slot leaves the queue at once: its handler never runs, so nothing it would
// have done (for keys, terminal injection) can happen, and no response is
// sent — the Hub has already stopped waiting for this RequestID. Checking
// connCtx alongside ctx closes the propagation window in context.cancelCtx
// (which cancels children in map order): connCtx is already cancelled before
// any running sibling wakes up and releases a dispatch slot. This never
// reports non-execution to the Hub; the Hub decides its own outcome when it
// gives up (for keys, keys_outcome_unknown unless non-execution is proven
// otherwise).
func (c *ControlChannelClient) runRequest(ctx, connCtx context.Context, done func(), conn *wsprotocol.Connection, req wsprotocol.RequestEnvelope) {
	defer c.wg.Done()
	defer done()

	// Acquire dispatch semaphore to limit concurrent goroutines.
	select {
	case c.dispatchSem <- struct{}{}:
		defer func() { <-c.dispatchSem }()
	case <-ctx.Done():
		c.logQueuedCancel(req)
		return
	case <-connCtx.Done():
		c.logQueuedCancel(req)
		return
	case <-c.ctx.Done():
		return
	}
	// select picks at random when a slot and the cancel are both ready:
	// recheck so a request cancelled while queued never runs its handler.
	if ctx.Err() != nil || connCtx.Err() != nil {
		c.logQueuedCancel(req)
		return
	}

	serveTunneledRequest(ctx, c.handlers, c.connectionName, "broker.controlchannel.dispatch", c.log, req, func(resp *wsprotocol.ResponseEnvelope) error {
		return conn.WriteJSON(resp)
	})
}

// logQueuedCancel records, at debug level, that req was cancelled by the Hub
// before it obtained a dispatch slot and so never ran.
func (c *ControlChannelClient) logQueuedCancel(req wsprotocol.RequestEnvelope) {
	if c.config.Debug {
		c.log.Debug("Control channel request cancelled while queued; not dispatched",
			"requestID", req.RequestID, "method", req.Method, "path", req.Path)
	}
}

// connContext holds the shared parent context for all tunneled requests
// received on one WebSocket connection.
type connContext struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// clientContext returns the client's lifecycle context if Connect has
// initialized it, or context.Background() otherwise (e.g. unit tests that do
// not call Connect).
func (c *ControlChannelClient) clientContext() context.Context {
	c.mu.RLock()
	ctx := c.ctx
	c.mu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// connContext returns the shared parent context for conn, creating one on
// first use. Each connection's context is derived from the client's lifecycle
// context (c.ctx) so Close() cancels all in-flight requests immediately, while
// cancelRequestsForConn(conn) cancels only that connection's requests. A nil
// conn falls back to clientContext().
func (c *ControlChannelClient) connContext(conn *wsprotocol.Connection) context.Context {
	parent := c.clientContext()
	if conn == nil {
		return parent
	}
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	if c.connCtxs == nil {
		c.connCtxs = make(map[*wsprotocol.Connection]connContext)
	}
	cc, ok := c.connCtxs[conn]
	if !ok {
		ctx, cancel := context.WithCancel(parent)
		cc = connContext{ctx: ctx, cancel: cancel}
		c.connCtxs[conn] = cc
	}
	return cc.ctx
}

// requestCancel is one registration in ControlChannelClient.cancels. Its
// pointer identity lets unregisterCancel remove only its own entry, and conn
// scopes teardown cancellation to the connection that received the request.
type requestCancel struct {
	cancel context.CancelFunc
	conn   *wsprotocol.Connection
}

// registerCancel records the CancelFunc for a dispatched request (tagged with
// the connection it arrived on) so a later "cancel" message from the Hub or
// teardown of that connection can abort it, and returns the registration for
// unregisterCancel.
//
// RequestIDs are unique in practice (the Hub generates a UUID per request).
// Handling of a reused ID is best-effort: if one is reused while an earlier
// request with the same ID is still tracked, the new entry replaces the old
// one and, while it remains, a cancel for that ID cancels both requests. If
// the later request finishes first, its unregister removes the ID, and the
// earlier request can no longer be cancelled by a cancel frame.
//
// cancelMu guards only the map: it is never held while calling a handler or
// a CancelFunc, so the read loop cannot block on a running handler here.
func (c *ControlChannelClient) registerCancel(requestID string, conn *wsprotocol.Connection, cancel context.CancelFunc) *requestCancel {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	if c.cancels == nil {
		// Defensive lazy-init: NewControlChannelClient always sets this up,
		// but tests and other callers sometimes build a ControlChannelClient
		// via struct literal.
		c.cancels = make(map[string]*requestCancel)
	}
	entry := &requestCancel{cancel: cancel, conn: conn}
	if prev, ok := c.cancels[requestID]; ok {
		prevCancel := prev.cancel
		entry.cancel = func() {
			cancel()
			prevCancel()
		}
	}
	c.cancels[requestID] = entry
	return entry
}

// cancelRequestsForConn cancels every tracked request that arrived on conn.
// Called from runMessageLoop's teardown when conn drops, so queued requests
// leave the dispatch queue without running and running handlers observe
// context cancellation instead of continuing work whose response can no
// longer be delivered. Cancelling the shared per-connection parent context
// first ensures all queued and running requests observe cancellation
// atomically, so a running request releasing a dispatch slot cannot unblock a
// queued request before it is cancelled. Requests from other (newer)
// connections are untouched. cancelMu is never held while invoking CancelFuncs.
func (c *ControlChannelClient) cancelRequestsForConn(conn *wsprotocol.Connection) {
	if conn == nil {
		return
	}
	c.cancelMu.Lock()
	var connCancel context.CancelFunc
	if cc, ok := c.connCtxs[conn]; ok {
		connCancel = cc.cancel
		delete(c.connCtxs, conn)
	}
	var toCancel []context.CancelFunc
	for _, entry := range c.cancels {
		if entry.conn == conn {
			toCancel = append(toCancel, entry.cancel)
		}
	}
	c.cancelMu.Unlock()

	if connCancel != nil {
		connCancel()
	}
	for _, cancel := range toCancel {
		cancel()
	}
}

// unregisterCancel removes entry once its request has finished
// (successfully, with an error, or via cancellation, whether it ran or was
// cancelled while queued), so handleCancel can no longer find it. It leaves
// a newer registration for the same RequestID in place. If entry is the
// newer registration, removing it also drops the earlier request's only
// route to handleCancel (see registerCancel).
func (c *ControlChannelClient) unregisterCancel(requestID string, entry *requestCancel) {
	c.cancelMu.Lock()
	if c.cancels[requestID] == entry {
		delete(c.cancels, requestID)
	}
	c.cancelMu.Unlock()
}

// handleCancel aborts the context of an in-flight dispatched request in
// response to a "cancel" message from the Hub. The Hub sends this when it
// gives up waiting for a response — its own dispatch timeout elapsed, or
// the original caller's request was itself cancelled — so this request's
// work can stop instead of continuing to run (and potentially leak a
// started sandbox) after nobody is listening for the result. If the request
// already completed or is unknown (e.g. an old Hub replaying a stale
// RequestID, or the cancel arrived after the response was sent), this is a
// no-op.
func (c *ControlChannelClient) handleCancel(data []byte) error {
	var msg wsprotocol.CancelMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return fmt.Errorf("failed to parse cancel message: %w", err)
	}

	c.cancelMu.Lock()
	entry, ok := c.cancels[msg.RequestID]
	c.cancelMu.Unlock()

	if !ok {
		if c.config.Debug {
			c.log.Debug("Cancel for unknown or already-completed request", "requestID", msg.RequestID)
		}
		return nil
	}

	if c.config.Debug {
		c.log.Debug("Cancelling in-flight request", "requestID", msg.RequestID)
	}
	entry.cancel()
	return nil
}

// handleStreamOpen processes a stream open request.
func (c *ControlChannelClient) handleStreamOpen(data []byte) error {
	var open wsprotocol.StreamOpenMessage
	if err := json.Unmarshal(data, &open); err != nil {
		return fmt.Errorf("failed to parse stream open: %w", err)
	}

	if open.StreamID == "" {
		if c.log != nil {
			c.log.Warn("Rejecting stream open with empty stream ID", "type", open.StreamType)
		}
		return nil
	}

	if c.config.Debug && c.log != nil {
		c.log.Debug("Stream open requested via control channel",
			"streamID", open.StreamID,
			"type", open.StreamType,
			"slug", open.Slug,
		)
	}

	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()

	// Validate duplicate StreamID and StreamType before inserting into
	// c.streams or starting input.run. A duplicate ID is rejected without
	// overwriting the live handler or sending StreamClose (the Hub keys
	// hc.streams by StreamID, so a StreamClose would tear down the live
	// stream). An unsupported StreamType is rejected without registration and
	// answered with StreamClose so the Hub does not hang waiting for it.
	c.streamMu.Lock()
	if c.streams == nil {
		c.streams = make(map[string]*StreamHandler)
	}
	if _, exists := c.streams[open.StreamID]; exists {
		c.streamMu.Unlock()
		if c.log != nil {
			c.log.Warn("Ignoring duplicate stream open for active stream",
				"streamID", open.StreamID,
				"type", open.StreamType,
			)
		}
		return nil
	}
	if open.StreamType != wsprotocol.StreamTypePTY {
		c.streamMu.Unlock()
		if c.log != nil {
			c.log.Warn("Rejecting unsupported stream type",
				"streamID", open.StreamID,
				"type", open.StreamType,
			)
		}
		c.reportStreamOpenRejection(conn, open.StreamID, wsprotocol.CloseReasonStreamOpenFailed, wsprotocol.ClosePTYProtocolError)
		return nil
	}

	// Create stream handler, recording the opening connection so outbound
	// frames are never written to a newer connection after a reconnect.
	handler := &StreamHandler{
		streamID:   open.StreamID,
		streamType: open.StreamType,
		slug:       open.Slug,
		projectID:  open.ProjectID,
		conn:       conn,
		// Unbuffered: input waits in the byte-bounded input queue instead.
		dataCh:   make(chan []byte),
		resizeCh: make(chan [2]int, 8),
		closeCh:  make(chan struct{}),
		input:    newStreamInputQueue(StreamInputLimit),
	}
	c.streams[open.StreamID] = handler
	c.streamMu.Unlock()

	go handler.input.run(handler.dataCh, handler.closeCh)

	startPTY := c.startPTYStream
	if startPTY == nil {
		startPTY = c.handlePTYStream
	}
	go startPTY(handler, open.Cols, open.Rows)

	return nil
}

// reportStreamOpenRejection sends a StreamClose frame to the Hub for a
// stream_open that was rejected before registration, running asynchronously
// via goTracked so the read loop never blocks on a write.
func (c *ControlChannelClient) reportStreamOpenRejection(conn *wsprotocol.Connection, streamID, reason string, code int) {
	if conn == nil {
		return
	}
	closeMsg := wsprotocol.NewStreamCloseMessage(streamID, reason, code)
	c.goTracked(func() {
		if err := conn.WriteJSON(closeMsg); err != nil && c.log != nil {
			c.log.Warn("Failed to report rejected stream open to Hub", "streamID", streamID, "code", code, "error", err)
		}
	})
}

// handleStreamData processes incoming stream data.
func (c *ControlChannelClient) handleStreamData(data []byte) error {
	var frame wsprotocol.StreamFrame
	if err := json.Unmarshal(data, &frame); err != nil {
		return fmt.Errorf("failed to parse stream frame: %w", err)
	}

	c.streamMu.RLock()
	handler, ok := c.streams[frame.StreamID]
	c.streamMu.RUnlock()

	if !ok {
		if c.config.Debug {
			c.log.Debug("Data for unknown stream", "streamID", frame.StreamID)
		}
		return nil
	}

	if handler.isClosed() {
		// Already closed with a reported code (e.g. input overflow) and
		// waiting for the Hub's close; late input is not delivered.
		return nil
	}

	if handler.input == nil {
		// Only handlers built outside handleStreamOpen (tests, with a
		// buffered dataCh) lack an input queue. Hand off without blocking
		// the read loop; on a full channel, close with the overflow code
		// rather than dropping the frame.
		select {
		case handler.dataCh <- frame.Data:
		default:
			c.closeStreamAsync(handler, closeReasonInputOverflow, closeCodeInputOverflow)
		}
		return nil
	}

	if !handler.input.push(frame.Data) {
		c.log.Warn("Stream input exceeded the buffer limit; closing stream",
			"streamID", frame.StreamID, "limitBytes", StreamInputLimit)
		c.closeStreamAsync(handler, closeReasonInputOverflow, closeCodeInputOverflow)
	}

	return nil
}

// isClosed reports whether the stream has been closed.
func (h *StreamHandler) isClosed() bool {
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	return h.closed
}

// claimClose closes the stream locally and reports whether this call did
// it. Exactly one path claims each stream, and only a claiming path that is
// responsible for telling the Hub (closeStreamAsync, CloseStream) sends a
// StreamClose, so the Hub sees one close code per stream.
func (h *StreamHandler) claimClose() bool {
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	if h.closed {
		return false
	}
	h.closed = true
	close(h.closeCh)
	return true
}

// closeStreamAsync closes handler's stream locally at once and, if this call
// claimed the close, reports it to the Hub from a separate goroutine so the
// read loop never waits on the write. The handler stays registered, marked
// closed, until the Hub's StreamClose or a CloseStream call removes it; a
// CloseStream that finds it already claimed sends nothing, so a PTY
// goroutine finishing at the same time cannot report a second code.
//
// It reports whether a report was started: false if another path already
// closed the stream, or if the client is closing.
func (c *ControlChannelClient) closeStreamAsync(handler *StreamHandler, reason string, code int) bool {
	if !handler.claimClose() {
		return false
	}
	c.mu.RLock()
	currentConn := c.conn
	c.mu.RUnlock()

	conn := handler.conn
	if conn == nil {
		// Handlers built directly in tests may not set handler.conn.
		conn = currentConn
	}
	if conn == nil || conn != currentConn {
		if c.log != nil {
			c.log.Debug("Dropping async stream close after control channel reconnect", "streamID", handler.streamID, "reason", reason, "code", code)
		}
		return false
	}
	closeMsg := wsprotocol.NewStreamCloseMessage(handler.streamID, reason, code)
	return c.goTracked(func() {
		if err := conn.WriteJSON(closeMsg); err != nil {
			c.log.Warn("Failed to report stream close to Hub", "streamID", handler.streamID, "code", code, "error", err)
		}
	})
}

// goTracked runs f in a goroutine counted by c.wg, unless Close has started.
// The read loop is not itself tracked and can still be handling a frame
// after Close cancels c.ctx, so an unguarded c.wg.Add there could run
// concurrently with Close's c.wg.Wait at a zero count, which WaitGroup does
// not allow. Checking c.ctx and adding under c.mu, which Close holds while
// cancelling, orders every Add either before Close's Wait or not at all.
func (c *ControlChannelClient) goTracked(f func()) bool {
	if !c.addTracked() {
		return false
	}
	go func() {
		defer c.wg.Done()
		f()
	}()
	return true
}

// addTracked adds one to c.wg unless Close has started, and reports whether
// it did; the caller must then call c.wg.Done exactly once. See goTracked for
// why the check and the Add happen together under c.mu.
func (c *ControlChannelClient) addTracked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx != nil && c.ctx.Err() != nil {
		return false
	}
	c.wg.Add(1)
	return true
}

// handleStreamClose processes a stream close message.
func (c *ControlChannelClient) handleStreamClose(data []byte) error {
	var closeMsg wsprotocol.StreamCloseMessage
	if err := json.Unmarshal(data, &closeMsg); err != nil {
		return fmt.Errorf("failed to parse stream close: %w", err)
	}

	c.streamMu.Lock()
	handler, ok := c.streams[closeMsg.StreamID]
	if ok {
		delete(c.streams, closeMsg.StreamID)
	}
	c.streamMu.Unlock()

	if handler != nil {
		handler.closeMu.Lock()
		if !handler.closed {
			handler.closed = true
			close(handler.closeCh)
		}
		handler.closeMu.Unlock()
	}

	if c.config.Debug {
		c.log.Debug("Control channel stream closed", "streamID", closeMsg.StreamID, "reason", closeMsg.Reason)
	}

	return nil
}

// handleStreamResize processes a stream resize message.
func (c *ControlChannelClient) handleStreamResize(data []byte) error {
	var resizeMsg wsprotocol.StreamResizeMessage
	if err := json.Unmarshal(data, &resizeMsg); err != nil {
		return fmt.Errorf("failed to parse stream resize: %w", err)
	}

	c.streamMu.RLock()
	handler, ok := c.streams[resizeMsg.StreamID]
	c.streamMu.RUnlock()

	if !ok {
		return nil // Stream not found, ignore
	}

	// Send resize to handler (non-blocking)
	select {
	case handler.resizeCh <- [2]int{resizeMsg.Cols, resizeMsg.Rows}:
	default:
		// Channel full, drop oldest resize
		select {
		case <-handler.resizeCh:
		default:
		}
		handler.resizeCh <- [2]int{resizeMsg.Cols, resizeMsg.Rows}
	}

	return nil
}

// handlePTYStream handles a PTY stream by looking up the agent and starting a PTY session.
func (c *ControlChannelClient) handlePTYStream(handler *StreamHandler, cols, rows int) {
	c.log.Info("PTY stream started via control channel",
		"slug", handler.slug,
		"cols", cols,
		"rows", rows,
	)

	// Look up the container ID for this agent
	if c.agentLookup == nil {
		c.log.Error("PTY stream failed: no agent lookup configured", "slug", handler.slug)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonInternalError, wsprotocol.ClosePTYInternalError)
		return
	}

	result, err := c.agentLookup.LookupAgent(c.ctx, handler.slug, handler.projectID)
	if err != nil {
		if errors.Is(err, ErrAgentListUnavailable) {
			// The container runtime itself failed to answer (e.g. an
			// intermittent `docker ps` error), not "no such agent". Send a
			// retriable code so the client re-attaches instead of giving up.
			c.log.Warn("PTY stream failed: agent lookup unavailable", "slug", handler.slug, "error", err)
			_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonRuntimeUnavailable, wsprotocol.ClosePTYUpstreamUnavailable)
			return
		}
		c.log.Error("PTY stream failed: agent lookup error", "slug", handler.slug, "error", err)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonAgentNotFound, wsprotocol.ClosePTYAgentNotFound)
		return
	}
	if result == nil {
		// A well-behaved AgentLookup never returns (nil, nil); don't
		// dereference it or guess the agent is gone if one does — treat it
		// the same as a list-unavailable failure and retry.
		c.log.Error("PTY stream failed: agent lookup returned no result and no error", "slug", handler.slug)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonRuntimeUnavailable, wsprotocol.ClosePTYUpstreamUnavailable)
		return
	}

	if result.ContainerID == "" {
		c.log.Error("PTY stream failed: container not found", "slug", handler.slug)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonAgentNotFound, wsprotocol.ClosePTYAgentNotFound)
		return
	}

	// Refuse attach when the container is held unverified due to a missing
	// host bind mount source (ptone/scion#7171).
	if checker, ok := c.agentLookup.(UnverifiedMountChecker); ok &&
		checker.IsContainerMountsUnverified(result.RuntimeName, result.ContainerID, handler.slug, handler.projectID) {
		c.log.Warn("PTY stream refused: container mounts unverified", "slug", handler.slug, "containerID", result.ContainerID, "runtime", result.RuntimeName)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonMountsUnverified, wsprotocol.ClosePTYForbidden)
		return
	}

	// The container is already definitively stopped: no tmux session will
	// ever come up in it, so there's no reason to start the PTY session and
	// let it exhaust the full waitForTmuxSession timeout before
	// classifyAttachEnd reaches the same conclusion post-hoc. This is the
	// same runtime-authoritative Phase signal classifyAttachEnd's
	// containerRunningState uses; an unknown or running phase falls through
	// to the normal attach path unchanged.
	if runningResultFromPhase(result.Phase) == runningNo || isDialerBlockedPhase(result.Runtime, result.Phase) {
		c.log.Info("PTY stream: container is not running, ending the attach without waiting for tmux", "slug", handler.slug, "phase", result.Phase)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonAgentStopped, wsprotocol.ClosePTYSessionGone)
		return
	}

	c.log.Debug("PTY stream found container", "slug", handler.slug, "containerID", result.ContainerID, "runtime", result.RuntimeName)

	// Get the runtime command - use agent-specific runtime if available, else default
	runtimeCmd := result.RuntimeName
	if runtimeCmd == "" {
		runtimeCmd = c.agentLookup.RuntimeCommand()
	}

	// Reject before starting the tmux exec when the matched runtime has no
	// exec/attach/TTY primitive at all (scionrt.HasAttachSupport, asked of
	// the live instance the lookup above actually matched) — the same
	// pre-upgrade rejection handleAgentAttach applies to the direct-connect
	// path, applied here before the control-channel stream does any
	// runtime-specific work. Without this, an opted-out runtime only fails
	// once StreamPTYHandler.Run() actually tries to start it, at a point
	// where the Hub has already told its own client the stream is open.
	//
	// This is a distinct, terminal close code (4501/attach_unsupported),
	// distinct from the retriable 4503/session_not_ready used for a
	// readiness failure: a runtime that will never support attach must not
	// look the same on the wire as a broker that is merely still starting up.
	if !scionrt.HasAttachSupport(result.Runtime) {
		c.log.Info("PTY stream: runtime does not support attach", "slug", handler.slug, "runtime", runtimeCmd)
		_ = c.CloseStream(handler.streamID, wsprotocol.CloseReasonAttachUnsupported, wsprotocol.ClosePTYAttachUnsupported)
		return
	}

	// Start the actual PTY session. handlePTYStreamWithAgent classifies why
	// it ended and reports the close itself (or skips reporting entirely if
	// the Hub already closed the stream).
	c.handlePTYStreamWithAgent(handler, cols, rows, result.ContainerID, runtimeCmd, result.ExecUser, result.Namespace, result.K8sConfig, result.K8sClientset, result.Runtime)

	c.log.Info("PTY stream ended via control channel", "slug", handler.slug)
}

// SendStreamData sends data on a stream. Frames are written only to the
// connection on which the stream was opened; if the stream is no longer
// registered or the client has reconnected on a newer connection, the frame
// is dropped with a debug log instead of leaking to the new Hub session.
func (c *ControlChannelClient) SendStreamData(streamID string, data []byte) error {
	c.streamMu.RLock()
	handler, ok := c.streams[streamID]
	c.streamMu.RUnlock()

	if !ok {
		if c.log != nil {
			c.log.Debug("Dropping stream data for unknown or closed stream", "streamID", streamID)
		}
		return nil
	}

	// PTY goroutines are not tracked by c.wg and can outlive a connection,
	// so read c.conn under c.mu: a reconnect's doConnect may be writing it.
	c.mu.RLock()
	connected := c.connected
	currentConn := c.conn
	c.mu.RUnlock()

	if !connected {
		return fmt.Errorf("not connected")
	}

	conn := handler.conn
	if conn == nil {
		// Handlers built directly in tests may not set handler.conn.
		conn = currentConn
	}
	if conn == nil || conn != currentConn {
		if c.log != nil {
			c.log.Debug("Dropping stream data after control channel reconnect", "streamID", streamID)
		}
		return nil
	}

	frame := wsprotocol.NewStreamFrame(streamID, data)
	return conn.WriteJSON(frame)
}

// CloseStream closes a stream and reports code and reason to the Hub. If the
// stream is still registered but another path already closed it with a
// reported code (input overflow), CloseStream only unregisters it and sends
// nothing, so the Hub sees a single close code. Close frames are written only
// to the connection on which the stream was opened; after a disconnect or
// reconnect, close frames for old streams are dropped with a debug log.
func (c *ControlChannelClient) CloseStream(streamID, reason string, code int) error {
	// Claim closure while still holding streamMu (matching markDisconnected's
	// streamMu -> closeMu lock order) so a concurrent markDisconnected cannot
	// observe the stream already removed and return before handler.closeCh is
	// closed.
	c.streamMu.Lock()
	handler, ok := c.streams[streamID]
	var claimed bool
	if ok {
		delete(c.streams, streamID)
		claimed = handler.claimClose()
	}
	c.streamMu.Unlock()

	if !ok {
		if c.log != nil {
			c.log.Debug("Dropping stream close for unknown or closed stream", "streamID", streamID, "reason", reason, "code", code)
		}
		return nil
	}

	if !claimed {
		// Another path (input overflow) already closed the stream and
		// reported its code to the Hub; do not send a second one.
		return nil
	}

	// See SendStreamData for why c.conn is read under c.mu.
	c.mu.RLock()
	currentConn := c.conn
	c.mu.RUnlock()

	conn := handler.conn
	if conn == nil {
		// Handlers built directly in tests may not set handler.conn.
		conn = currentConn
	}
	if conn == nil || conn != currentConn {
		if c.log != nil {
			c.log.Debug("Dropping stream close after control channel reconnect", "streamID", streamID, "reason", reason, "code", code)
		}
		return nil
	}

	closeMsg := wsprotocol.NewStreamCloseMessage(streamID, reason, code)
	return conn.WriteJSON(closeMsg)
}

// markDisconnected updates the connection state and closes all open streams.
// It is idempotent: OnConnectionStateChange(false) fires only on a
// connected -> disconnected transition.
func (c *ControlChannelClient) markDisconnected() {
	c.mu.Lock()
	wasConnected := c.connected
	if wasConnected {
		c.disconnectedSince = c.clock()
	}
	c.connected = false
	var cb func(bool)
	if wasConnected {
		cb = c.config.OnConnectionStateChange
	}
	c.mu.Unlock()
	if cb != nil {
		cb(false)
	}

	// Close all streams
	c.streamMu.Lock()
	for _, handler := range c.streams {
		handler.claimClose()
	}
	c.streams = make(map[string]*StreamHandler)
	c.streamMu.Unlock()
}

// Close closes the control channel connection.
func (c *ControlChannelClient) Close() error {
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	conn := c.conn
	c.mu.Unlock()

	// Close the underlying connection before waiting on tracked goroutines so
	// runMessageLoop unblocks from ReadMessage and any in-flight writes fail
	// promptly instead of stalling Close until PongWait.
	var closeErr error
	if conn != nil {
		closeErr = conn.Close()
	}

	c.wg.Wait()
	return closeErr
}

// IsConnected returns whether the control channel is connected.
func (c *ControlChannelClient) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// SessionID returns the current session ID.
func (c *ControlChannelClient) SessionID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionID
}
