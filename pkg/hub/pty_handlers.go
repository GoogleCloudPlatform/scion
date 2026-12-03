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
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// PTY endpoint configuration
const (
	ptyReadBufferSize  = 4096
	ptyWriteBufferSize = 4096
	ptyPongWait        = 60 * time.Second
	ptyPingInterval    = 30 * time.Second
	ptyWriteWait       = 10 * time.Second
)

// ptyKeepaliveConfig configures wsprotocol.StartKeepalive for PTY client
// connections. Only PingInterval, PongWait and WriteWait are used.
var ptyKeepaliveConfig = wsprotocol.ConnectionConfig{
	PingInterval: ptyPingInterval,
	PongWait:     ptyPongWait,
	WriteWait:    ptyWriteWait,
}

var ptyUpgrader = websocket.Upgrader{
	ReadBufferSize:  ptyReadBufferSize,
	WriteBufferSize: ptyWriteBufferSize,
	CheckOrigin: func(r *http.Request) bool {
		// Auth is checked before upgrade
		return true
	},
}

// handleAgentPTY handles WebSocket connections for PTY access to an agent.
// Route: GET /api/v1/agents/{id}/pty
func (s *Server) handleAgentPTY(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Extract agent ID from path
	agentID := extractAgentIDFromPTYPath(r.URL.Path)
	if agentID == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid agent ID", nil)
		return
	}

	// Check authentication - support both Bearer token and ticket parameter
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		// Check for ticket parameter (for browser clients)
		ticket := r.URL.Query().Get("ticket")
		if ticket != "" {
			// Validate ticket (single-use token)
			identity = s.validatePTYTicket(ctx, ticket)
			if identity != nil {
				// Carry the ticket identity on the request so the authorization
				// helper below gates the principal this handler authenticated
				// rather than finding no identity and rejecting the connection.
				ctx = contextWithIdentity(ctx, identity)
				r = r.WithContext(ctx)
			}
		}
	}

	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "Authentication required", nil)
		return
	}
	// A conduit PTY stream keeps this identity: for a hub user token it
	// carries the session generation the request was authenticated with. A
	// hub user token request without one is refused, never defaulted
	// (conduitCaptureSessionGeneration).
	captured, ok := conduitCaptureSessionGeneration(ctx, identity)
	if !ok {
		refuseConduitUncapturedSessionGeneration(w)
		return
	}
	identity = captured

	// Get agent details
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		NotFound(w, "Agent")
		return
	}

	// Shell execution containers hold human CLI credentials (ptone/scion#8812
	// §3.4 S1, G3): no agent principal or delegated agent credential may attach.
	// Keyed on the agent, not the experiment flag.
	if isShellAgent(agent) && (isDelegatedAgentIdentity(identity) || identity.Type() == "agent") {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "execution container: human principals only", nil)
		return
	}

	// An agent delegated credential is decided by its own procedure, on
	// this handshake only; the established session is not re-checked
	// (.design/agent-delegation.md §16.6). Every other caller kind keeps
	// the shared agent-target rule below.
	if !admitDelegatedAgentHandler(w, r, opAgentAttach, agent) {
		return
	}
	if isDelegatedAgentIdentity(identity) {
		if !s.authorizeDelegatedAttach(w, r, identity, agent) {
			return
		}
	} else if !s.authorizeAgentLifecycle(w, r, agent, ActionAttach) {
		// Enforce authorization for every caller kind. A user passes on
		// ActionAttach against the agent; an agent passes on
		// ScopeAgentLifecycle within its own project. Attaching a PTY is not
		// read-class, so the agent project read baseline deliberately does
		// not reach it.
		return
	}

	// The path checks run for both WebSocket and preflight requests, through
	// the one decision (resolvePTYPath), so a preflight 200 names the path
	// the attach takes. Browsers cannot read the HTTP status of a failed
	// WebSocket handshake (they only observe 1006), so the preflight is
	// where a web client learns "no broker, stop" (422) versus "broker
	// down, retry" (503).
	decision := s.resolvePTYPath(ctx, identity, agent)
	if decision.Path == ptyPathNone {
		writeError(w, decision.Status, decision.Code, decision.Message, decision.details())
		return
	}

	// An authorized non-WS request with an available path is a preflight
	// check: return 200 to signal "you have permission and the agent is
	// attachable". Auth errors are already handled above for both kinds.
	if !isWebSocketUpgrade(r) {
		writePTYPreflightOK(w, decision)
		return
	}

	// Upgrade to WebSocket
	conn, err := ptyUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("WebSocket upgrade failed for agent", "agent_id", agentID, "error", err)
		return
	}

	if decision.Path == ptyPathAgent {
		s.runAgentPTY(ctx, conn, identity, agent, r.URL.Query())
		return
	}

	// Get terminal size from query params
	cols := 80
	rows := 24
	if c := r.URL.Query().Get("cols"); c != "" {
		_, _ = fmt.Sscanf(c, "%d", &cols)
	}
	if rowStr := r.URL.Query().Get("rows"); rowStr != "" {
		_, _ = fmt.Sscanf(rowStr, "%d", &rows)
	}

	// Create PTY session
	// Use agent.Slug for the stream since that's what the broker uses to look up containers
	// (containers are labeled with scion.name=<slug>)
	up := &brokerPTYUpstream{cc: s.controlChannel, brokerID: agent.RuntimeBrokerID, agentSlug: agent.Slug, projectID: agent.ProjectID}
	up.open = s.brokerPTYOpener(agent)
	session := newPTYSessionWithUpstream(ctx, agent.Slug, conn, up, cols, rows)
	session.credentialCheck = s.ptyTokenCredentialCheck(ctx, agent)
	defer session.Close()

	logPTYSessionStarted(agentID, agent.Slug, agent.RuntimeBrokerID, identity.ID())

	// Run the session
	if err := session.Run(); err != nil && !isExpectedPTYEnd(err) {
		slog.Error("PTY session error", "agent_id", agentID, "slug", agent.Slug, "error", err)
	}

	code, reason := session.CloseCause()
	logPTYSessionEnded(agentID, agent.Slug, agent.RuntimeBrokerID, code, reason)
}

// authorizeDelegatedAttach decides agent.attach on agent for an agent
// delegated credential at the PTY handshake (and so at every reconnect,
// which is a new handshake). A denial answers 403 forbidden and never
// carries the decision's reason (.design/agent-delegation.md §11.4).
func (s *Server) authorizeDelegatedAttach(w http.ResponseWriter, r *http.Request, identity Identity, agent *store.Agent) bool {
	if isShellAgent(agent) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "execution container: human principals only", nil)
		return false
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(identity),
		Credential: credentialContextForIdentity(identity),
		Resource:   agentResource(agent),
		Action:     ActionAttach,
		Permission: "agent.attach",
	})
	if !decision.Allowed {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, agentTargetDenyMessage, nil)
		return false
	}
	return true
}

// logPTYSessionStarted logs the start of a PTY session. routedBrokerID is
// agent.RuntimeBrokerID, the broker ControlChannelManager.OpenStream
// actually routes this session's stream to. It is logged under its own
// field name rather than "broker_id" so it is never confused with the
// process-wide broker_id attr a combo-mode server attaches to every log
// line (see the slog.SetDefault call in cmd/server_foreground.go): that
// attr names the locally co-located broker, which is not necessarily the
// one that ends up enforcing (or refusing) this particular attach.
func logPTYSessionStarted(agentID, slug, routedBrokerID, userID string) {
	slog.Info("PTY session started", "agent_id", agentID, "slug", slug, "user", userID, "routed_broker_id", routedBrokerID)
}

// logPTYSessionEnded logs the end of a PTY session. See logPTYSessionStarted
// for why routedBrokerID is carried under its own field rather than the
// process-wide broker_id attr.
func logPTYSessionEnded(agentID, slug, routedBrokerID string, code int, reason string) {
	slog.Info("PTY session ended", "agent_id", agentID, "slug", slug, "routed_broker_id", routedBrokerID,
		"close_code", code, "close_reason", reason)
}

// extractAgentIDFromPTYPath extracts the agent ID from a PTY path.
// Path format: /api/v1/agents/{id}/pty
func extractAgentIDFromPTYPath(path string) string {
	const prefix = "/api/v1/agents/"
	const suffix = "/pty"

	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return ""
	}

	path = strings.TrimPrefix(path, prefix)
	path = strings.TrimSuffix(path, suffix)
	return path
}

// validatePTYTicket validates a single-use PTY ticket.
// Returns the identity associated with the ticket, or nil if invalid.
func (s *Server) validatePTYTicket(ctx context.Context, ticket string) Identity {
	// For now, tickets are not implemented - return nil
	// TODO: Implement ticket validation for browser clients
	_ = ctx
	_ = ticket
	return nil
}

// PTYSession manages a PTY WebSocket session: it bridges the client leaf
// protocol (JSON data/resize/ping/pong) to an upstream PTY stream, either
// the broker's control channel or the agent's conduit session.
type PTYSession struct {
	ctx         context.Context
	cancel      context.CancelFunc
	agentID     string
	conn        *websocket.Conn
	up          ptyUpstream
	cols        int
	rows        int
	writeMu     sync.Mutex
	closed      bool
	closeCode   int
	closeReason string
	closeMu     sync.Mutex
	// credentialCheck, when set, is called every
	// streamCredentialRecheckInterval while the session runs; a false
	// result ends the session with errPTYCredentialEnded.
	credentialCheck func(context.Context) bool
}

// errPTYCredentialEnded ends a PTY session whose credential stops
// authorizing it. The client receives 4401 authz_expired, the code and
// reason of a conduit stream whose authorization fails a re-check.
var errPTYCredentialEnded = errors.New("pty: the credential does not authorize this session")

// ptyTokenCredentialCheck returns the credential check of a PTY session
// opened by the request in ctx on agent: for a user access token, the token
// must still validate and still pass agent.attach on the agent
// (streamCredentialStillAuthorized). Any other credential gets no check
// (nil), so a session keeps its terminal.
func (s *Server) ptyTokenCredentialCheck(ctx context.Context, agent *store.Agent) func(context.Context) bool {
	if !requestCredentialIsUAT(ctx) {
		return nil
	}
	res := agentResource(agent)
	return func(checkCtx context.Context) bool {
		return s.streamCredentialStillAuthorized(checkCtx, res, ActionAttach, "agent.attach")
	}
}

// ptyUpstream is the stream a PTYSession bridges the client to. Errors
// returned by Write and Read are already in the form ptyCloseCause
// classifies.
type ptyUpstream interface {
	// Open opens the stream with the initial terminal size.
	Open(ctx context.Context, cols, rows int) error
	// Read returns the next chunk of terminal output. The slice is valid
	// until the next Read.
	Read(ctx context.Context) ([]byte, error)
	// Write forwards client input.
	Write(data []byte) error
	// Resize forwards a terminal resize.
	Resize(cols, rows int) error
	// Close ends the stream. It is called once, and also when Open failed.
	Close()
}

// brokerPTYUpstream is a PTY stream on the broker's control channel.
type brokerPTYUpstream struct {
	cc        *ControlChannelManager
	brokerID  string
	agentSlug string
	projectID string
	// open opens the stream; nil means the broker's current control
	// channel (ControlChannelManager.OpenStream).
	open   func(ctx context.Context, cols, rows int) (*StreamProxy, error)
	stream *StreamProxy
}

func (u *brokerPTYUpstream) Open(ctx context.Context, cols, rows int) error {
	open := u.open
	if open == nil {
		open = func(ctx context.Context, cols, rows int) (*StreamProxy, error) {
			return u.cc.OpenStream(ctx, u.brokerID, wsprotocol.StreamTypePTY, u.agentSlug, u.projectID, cols, rows)
		}
	}
	st, err := open(ctx, cols, rows)
	if err != nil {
		return err
	}
	u.stream = st
	return nil
}

func (u *brokerPTYUpstream) Read(ctx context.Context) ([]byte, error) {
	return u.stream.Read(ctx)
}

// errPTYStreamNoOwner is returned by brokerPTYUpstream.Write and Resize
// for a stream with no owning control channel connection.
var errPTYStreamNoOwner = errors.New("pty: stream has no control channel connection")

// owner returns the control channel connection that owns the stream, or nil.
// Per-stream writes go to it, never to the broker's current connection: a
// stream id is valid only on the connection that opened it, and after a
// reconnect the current connection is a session that never had the stream
// (ptone/scion#5869). Once the owner is closed its writes fail.
func (u *brokerPTYUpstream) owner() *BrokerConnection {
	if u.stream == nil {
		return nil
	}
	return u.stream.owner
}

func (u *brokerPTYUpstream) Write(data []byte) error {
	owner := u.owner()
	if owner == nil {
		return &ptyBrokerWriteError{err: errPTYStreamNoOwner}
	}
	if err := owner.SendStreamData(u.stream.streamID, data); err != nil {
		return &ptyBrokerWriteError{err: err}
	}
	return nil
}

func (u *brokerPTYUpstream) Resize(cols, rows int) error {
	owner := u.owner()
	if owner == nil {
		return errPTYStreamNoOwner
	}
	return owner.ResizeStream(u.stream.streamID, cols, rows)
}

func (u *brokerPTYUpstream) Close() {
	if owner := u.owner(); owner != nil {
		_ = owner.CloseStream(u.stream.streamID, "session closed")
	}
}

// Session-ending errors, classified by Run into a close code.
type (
	// ptyClientReadError: reading from the client WebSocket failed.
	ptyClientReadError struct{ err error }
	// ptyClientWriteError: writing to the client WebSocket failed.
	ptyClientWriteError struct{ err error }
	// ptyBrokerWriteError: forwarding client input to the broker failed.
	ptyBrokerWriteError struct{ err error }
	// ptyStreamOpenError: opening the broker stream failed.
	ptyStreamOpenError struct{ err error }
)

func (e *ptyClientReadError) Error() string  { return "client read: " + e.err.Error() }
func (e *ptyClientReadError) Unwrap() error  { return e.err }
func (e *ptyClientWriteError) Error() string { return "client write: " + e.err.Error() }
func (e *ptyClientWriteError) Unwrap() error { return e.err }
func (e *ptyBrokerWriteError) Error() string { return "broker write: " + e.err.Error() }
func (e *ptyBrokerWriteError) Unwrap() error { return e.err }
func (e *ptyStreamOpenError) Error() string  { return "stream open: " + e.err.Error() }
func (e *ptyStreamOpenError) Unwrap() error  { return e.err }

// ptyCloseCause maps the error that ended a PTY session to the close code and
// reason sent to the client. The rows are the close-code table in
// pkg/wsprotocol/pty_close.go.
func ptyCloseCause(err error) (int, string) {
	var streamClosed *StreamClosedError
	var clientRead *ptyClientReadError
	var clientWrite *ptyClientWriteError
	var brokerWrite *ptyBrokerWriteError
	var streamOpen *ptyStreamOpenError
	switch {
	case errors.Is(err, errPTYCredentialEnded):
		return wsprotocol.ClosePTYAuthRequired, conduitReasonAuthzExpired
	case errors.As(err, &streamClosed):
		// Broker StreamClose (already mapped from legacy codes) or broker
		// connection loss (4503): pass the cause through unchanged.
		return streamClosed.Code, streamClosed.Reason
	case errors.As(err, &streamOpen):
		return wsprotocol.ClosePTYUpstreamUnavailable, wsprotocol.CloseReasonStreamOpenFailed
	case errors.As(err, &brokerWrite):
		return wsprotocol.ClosePTYUpstreamUnavailable, wsprotocol.CloseReasonBrokerWriteFailed
	case errors.As(err, &clientRead):
		if isDeliberateClientClose(clientRead.err) {
			// Close-code row 1000: the client closed deliberately. (gorilla has
			// already echoed the client's own close frame, so this frame is
			// best effort.)
			return websocket.CloseNormalClosure, ""
		}
		// Read error without a close frame (pong timeout, TCP loss, or a
		// synthesized local-only CloseError such as 1006 on TCP FIN): the
		// client did not close deliberately, so never report 1000. The frame
		// is best effort; a client that still receives it may retry.
		return wsprotocol.ClosePTYInternalError, wsprotocol.CloseReasonClientReadFailed
	case errors.As(err, &clientWrite):
		return wsprotocol.ClosePTYInternalError, wsprotocol.CloseReasonClientWriteFailed
	default:
		return wsprotocol.ClosePTYInternalError, wsprotocol.CloseReasonInternalError
	}
}

// isDeliberateClientClose reports whether err wraps a WebSocket CloseError
// with a wire-sendable status code. Local-only sentinel codes synthesized by
// gorilla/websocket when no wire status was received (1006 CloseAbnormalClosure
// on a TCP FIN without a close frame, 1005 CloseNoStatusReceived on an empty
// close frame) return false.
func isDeliberateClientClose(err error) bool {
	var ce *websocket.CloseError
	return errors.As(err, &ce) && wsprotocol.IsSendableCloseCode(ce.Code)
}

// isExpectedPTYEnd reports whether err is an ordinary end of a PTY session
// (broker closed the stream, broker went away, client closed, the session's
// context was canceled) rather than a Hub-side failure worth logging as an
// error. A canceled context reaches here as the bare sentinel value from
// StreamProxy.Read or the readFromClient select loop, not wrapped around
// some other failure, so treating it as expected cannot hide a real one; the
// close code sent to the client is decided separately by ptyCloseCause,
// which this check does not influence.
func isExpectedPTYEnd(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errPTYCredentialEnded) {
		return true
	}
	var streamClosed *StreamClosedError
	if errors.As(err, &streamClosed) {
		return true
	}
	return isDeliberateClientClose(err)
}

// newPTYSession creates a PTY session on the broker's current control
// channel.
func newPTYSession(ctx context.Context, agentID, projectID, brokerID string, conn *websocket.Conn, cc *ControlChannelManager, cols, rows int) *PTYSession {
	return newPTYSessionWithUpstream(ctx, agentID, conn, &brokerPTYUpstream{
		cc: cc, brokerID: brokerID, agentSlug: agentID, projectID: projectID,
	}, cols, rows)
}

// newPTYSessionWithUpstream creates a PTY session bridging conn to up.
func newPTYSessionWithUpstream(ctx context.Context, agentID string, conn *websocket.Conn, up ptyUpstream, cols, rows int) *PTYSession {
	ctx, cancel := context.WithCancel(ctx)
	return &PTYSession{
		ctx:     ctx,
		cancel:  cancel,
		agentID: agentID,
		conn:    conn,
		up:      up,
		cols:    cols,
		rows:    rows,
	}
}

// Run starts the PTY session and blocks until it ends.
func (s *PTYSession) Run() error {
	// Open the upstream stream
	if err := s.up.Open(s.ctx, s.cols, s.rows); err != nil {
		err = &ptyStreamOpenError{err: err}
		s.closeWith(ptyCloseCause(err))
		return err
	}

	// Arm the read deadline, install the pong handler, and start the ping
	// loop. Keepalive writes share writeMu with the data-plane writes in
	// writeToClient, since a WebSocket connection allows only one writer at
	// a time.
	if err := wsprotocol.StartKeepalive(s.ctx, s.conn, &s.writeMu, ptyKeepaliveConfig); err != nil {
		s.closeWith(ptyCloseCause(err))
		return err
	}

	// Start goroutines for bidirectional data flow, and the credential
	// re-check when the session has one.
	errCh := make(chan error, 3)
	if s.credentialCheck != nil {
		go func() {
			errCh <- s.watchCredential()
		}()
	}

	// Client -> Broker
	go func() {
		errCh <- s.readFromClient()
	}()

	// Broker -> Client
	go func() {
		errCh <- s.readFromBroker()
	}()

	// Wait for either direction to fail; the first error decides the code.
	err := <-errCh
	s.closeWith(ptyCloseCause(err))
	return err
}

// watchCredential re-checks the session's credential every
// streamCredentialRecheckInterval until the session ends. It returns
// errPTYCredentialEnded when a check fails while the session is open.
func (s *PTYSession) watchCredential() error {
	t := time.NewTicker(streamCredentialRecheckInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-t.C:
			if !s.credentialCheck(s.ctx) {
				if err := s.ctx.Err(); err != nil {
					return err
				}
				return errPTYCredentialEnded
			}
		}
	}
}

// readFromClient reads messages from the WebSocket client and forwards to
// broker. The read deadline is armed by StartKeepalive before this goroutine
// starts, and extended by the pong handler it installs.
func (s *PTYSession) readFromClient() error {
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		default:
		}

		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return &ptyClientReadError{err: err}
		}

		// Parse the message
		env, err := wsprotocol.ParseEnvelope(data)
		if err != nil {
			continue // Ignore malformed messages
		}

		switch env.Type {
		case wsprotocol.TypeData:
			var msg wsprotocol.PTYDataMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			// Forward data upstream
			if err := s.up.Write(msg.Data); err != nil {
				return err
			}

		case wsprotocol.TypeResize:
			var msg wsprotocol.PTYResizeMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			// Forward resize upstream
			if err := s.up.Resize(msg.Cols, msg.Rows); err != nil {
				slog.Debug("PTY Resize forward failed", "agent_id", s.agentID, "error", err)
			}

		case wsprotocol.TypePing:
			// Application-level liveness probe from the client. Older Hubs
			// ignore unknown types, so clients can detect support by whether
			// a pong ever arrives.
			if err := s.writeToClient(wsprotocol.NewPongMessage()); err != nil {
				return &ptyClientWriteError{err: err}
			}
		}
	}
}

// readFromBroker reads data from the upstream stream and forwards to
// client.
func (s *PTYSession) readFromBroker() error {
	for {
		data, err := s.up.Read(s.ctx)
		if err != nil {
			return err
		}

		msg := wsprotocol.NewPTYDataMessage(data)
		if err := s.writeToClient(msg); err != nil {
			return &ptyClientWriteError{err: err}
		}
	}
}

// writeToClient writes a message to the WebSocket client.
func (s *PTYSession) writeToClient(v interface{}) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.conn.SetWriteDeadline(time.Now().Add(ptyWriteWait)); err != nil {
		return err
	}
	return s.conn.WriteJSON(v)
}

// Close closes the PTY session with a normal closure. Close-code row 1000:
// Close is a deliberate close by the session's owner (the handler's deferred
// cleanup, which is a no-op after Run has chosen a code, or a test). Paths
// that end because of a failure use closeWith with the matching code.
func (s *PTYSession) Close() {
	s.closeWith(websocket.CloseNormalClosure, "")
}

// CloseCause returns the close code and reason sent to the client, or
// (0, "") if the session has not been closed.
func (s *PTYSession) CloseCause() (int, string) {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	return s.closeCode, s.closeReason
}

// closeWith closes the PTY session, sending code and reason to the client in
// the WebSocket close frame. Only the first call takes effect. A code that
// cannot appear on the wire is replaced with 1011, and the reason is
// truncated to the RFC 6455 limit.
func (s *PTYSession) closeWith(code int, reason string) {
	if !wsprotocol.IsSendableCloseCode(code) {
		code = wsprotocol.ClosePTYInternalError
	}
	reason = wsprotocol.TruncateCloseReason(reason)

	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	s.closeCode = code
	s.closeReason = reason
	s.closeMu.Unlock()

	s.cancel()

	// Close the upstream stream
	s.up.Close()

	// Close client WebSocket
	s.writeMu.Lock()
	_ = s.conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason),
		time.Now().Add(ptyWriteWait),
	)
	s.writeMu.Unlock()
	_ = s.conn.Close()
}

// CreatePTYTicket creates a single-use ticket for PTY access.
// This is used for browser clients that can't send headers during WebSocket upgrade.
func (s *Server) CreatePTYTicket(ctx context.Context, userID, agentID string) (string, error) {
	// Generate a secure random ticket
	ticket := uuid.New().String()

	// TODO: Store ticket with expiration (e.g., 60 seconds)
	// For now, this is a placeholder
	_ = ctx
	_ = userID
	_ = agentID

	return ticket, nil
}
