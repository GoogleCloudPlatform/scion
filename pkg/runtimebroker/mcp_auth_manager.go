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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/creack/pty"
)

const (
	// mcpAuthMaxCaptureBytes bounds in-memory PTY/exec output buffering before
	// discarding raw bytes.
	mcpAuthMaxCaptureBytes = 64 * 1024

	// mcpAuthNonceEnvVar is injected into container-side processes for causal
	// cleanup without affecting unrelated processes.
	mcpAuthNonceEnvVar = envpolicy.MCPAuthNonceEnvVar
)

// mcpAuthTarget describes the resolved Docker container placement on this broker.
type mcpAuthTarget struct {
	RuntimeCmd  string
	ContainerID string
	RunID       string
	AgentID     string
	ExecUser    string
	WorkDir     string
}

// mcpAuthLoginProcess represents a running private PTY login process.
type mcpAuthLoginProcess interface {
	Output() io.Reader
	Wait() (exitCode int, err error)
	Terminate(ctx context.Context)
}

// mcpAuthExecutor abstracts container-side process execution so the manager's
// state machine, exclusivity, deadline, and leakage invariants can be tested
// deterministically without a live Docker daemon.
type mcpAuthExecutor interface {
	// RunExec runs a short-lived non-interactive command (version check or
	// `claude mcp get`) inside the container with bounded output capture.
	RunExec(ctx context.Context, target mcpAuthTarget, nonce string, argv []string) (exitCode int, output string, err error)

	// StartLoginPTY launches `claude mcp login <name> --no-browser` in a
	// private PTY without tmux or a shell.
	StartLoginPTY(ctx context.Context, target mcpAuthTarget, nonce string, argv []string) (mcpAuthLoginProcess, error)

	// ContainerExists reports whether the exact container ID is still running.
	ContainerExists(ctx context.Context, target mcpAuthTarget) bool
}

type mcpAuthExclusivityKey struct {
	HubID       string
	ProjectID   string
	ContainerID string
	ServerName  string
}

type mcpAuthSession struct {
	mu sync.Mutex

	binding      mcpauth.BrokerBinding
	target       mcpAuthTarget
	mode         mcpauth.Mode
	state        mcpauth.State
	eventSeq     int64
	callbackPort int
	errorCode    *mcpauth.ErrorCode
	verifiedAt   *time.Time
	expiresAt    time.Time
	terminalAt   *time.Time

	// Private in-memory authorization link (never persisted, never logged,
	// never returned in status receipts).
	authURL *harness.ParsedAuthURL

	// Active process cancellation & check single-flight guard.
	cancelFunc   context.CancelFunc
	loginProc    mcpAuthLoginProcess
	checkRunning bool
}

func (s *mcpAuthSession) receiptLocked() mcpauth.BrokerAttemptReceipt {
	var ec *mcpauth.ErrorCode
	if s.errorCode != nil {
		v := *s.errorCode
		ec = &v
	}
	var vt *time.Time
	if s.verifiedAt != nil {
		t := *s.verifiedAt
		vt = &t
	}
	return mcpauth.BrokerAttemptReceipt{
		AttemptID:    s.binding.AttemptID,
		ProcessNonce: s.binding.ProcessNonce,
		ContainerID:  s.binding.ContainerID,
		State:        s.state,
		EventSeq:     s.eventSeq,
		CallbackPort: s.callbackPort,
		URLAvailable: s.state == mcpauth.StateAwaitingAuthorization && s.authURL != nil,
		ErrorCode:    ec,
		VerifiedAt:   vt,
		ExpiresAt:    s.expiresAt,
	}
}

func (s *mcpAuthSession) clearAuthURLLocked() {
	s.authURL = nil
}

// MCPAuthManager owns broker-side private PTY login sessions, process
// exclusivity, container-side cleanup, and 10-minute terminal receipt retention.
type MCPAuthManager struct {
	mu       sync.Mutex
	sessions map[string]*mcpAuthSession       // attemptID -> session
	active   map[mcpAuthExclusivityKey]string // exclusivityKey -> attemptID
	adapter  *harness.ClaudeMCPAuthAdapter
	executor mcpAuthExecutor
	nowFunc  func() time.Time
}

// NewMCPAuthManager creates a production MCPAuthManager backed by Docker exec + PTY.
func NewMCPAuthManager() *MCPAuthManager {
	return &MCPAuthManager{
		sessions: make(map[string]*mcpAuthSession),
		active:   make(map[mcpAuthExclusivityKey]string),
		adapter:  harness.NewClaudeMCPAuthAdapter(),
		executor: &dockerMCPAuthExecutor{},
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

func (m *MCPAuthManager) now() time.Time {
	return m.nowFunc().UTC().Truncate(time.Microsecond)
}

func exclusivityKey(b mcpauth.BrokerBinding) mcpAuthExclusivityKey {
	return mcpAuthExclusivityKey{
		HubID:       b.HubID,
		ProjectID:   b.ProjectID,
		ContainerID: b.ContainerID,
		ServerName:  b.ServerName,
	}
}

func bindingMatches(stored, incoming mcpauth.BrokerBinding) bool {
	if incoming.ContainerID != "" {
		if stored.ContainerID != incoming.ContainerID {
			return false
		}
	} else if incoming.AgentRunID == "" && incoming.AgentID == "" {
		// When ContainerID is blank (e.g. Hub Start receipt was never applied),
		// require a non-empty run or agent pin just as Start does.
		return false
	}
	return stored.HubID == incoming.HubID &&
		stored.ProjectID == incoming.ProjectID &&
		stored.AgentID == incoming.AgentID &&
		stored.AgentRunID == incoming.AgentRunID &&
		stored.AgentGeneration == incoming.AgentGeneration &&
		stored.ConfigSHA256 == incoming.ConfigSHA256 &&
		stored.AttemptID == incoming.AttemptID &&
		stored.ProcessNonce == incoming.ProcessNonce &&
		stored.ServerName == incoming.ServerName
}

// pruneExpiredReceiptsLocked removes terminal receipts older than 10 minutes.
func (m *MCPAuthManager) pruneExpiredReceiptsLocked(now time.Time) {
	cutoff := now.Add(-mcpauth.BrokerTerminalReceiptRetention)
	for id, sess := range m.sessions {
		sess.mu.Lock()
		isOldTerminal := sess.state.IsTerminal() && sess.terminalAt != nil && !sess.terminalAt.After(cutoff)
		sess.mu.Unlock()
		if isOldTerminal {
			delete(m.sessions, id)
		}
	}
}

func (m *MCPAuthManager) releaseActiveKey(key mcpAuthExclusivityKey, attemptID string) {
	m.mu.Lock()
	if cur, ok := m.active[key]; ok && cur == attemptID {
		delete(m.active, key)
	}
	m.mu.Unlock()
}

// Start begins a private login or check-only attempt under the broker's
// exclusivity mutex. Idempotent for the same attempt_id + binding.
func (m *MCPAuthManager) Start(ctx context.Context, target mcpAuthTarget, req mcpauth.BrokerStartRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	if !isDockerCompatibleRuntime(target.RuntimeCmd) {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusUnprocessableEntity,
			ErrorCode:  mcpauth.ErrUnsupportedRuntime,
			Message:    "MCP client auth requires the Docker runtime",
		}
	}
	if err := m.adapter.ValidateServerName(req.Binding.ServerName); err != nil {
		if be, ok := err.(*mcpauth.BrokerError); ok {
			be.StatusCode = http.StatusUnprocessableEntity
			return nil, be
		}
		return nil, err
	}
	if req.Binding.AttemptID == "" || req.Binding.ProcessNonce == "" {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  mcpauth.ErrConfigurationMismatch,
			Message:    "attempt_id and process_nonce are required",
		}
	}
	if target.ContainerID == "" {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "resolved live container ID is empty",
		}
	}
	if req.Binding.ContainerID == "" && req.Binding.AgentRunID == "" && req.Binding.AgentID == "" {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  mcpauth.ErrConfigurationMismatch,
			Message:    "container placement pin (container_id, agent_run_id, or agent_id) is required",
		}
	}
	// Enforce exact live container pinning with no prefix escape hatch (design.md §1/§4/§5).
	if req.Binding.ContainerID != "" && req.Binding.ContainerID != target.ContainerID {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "container placement does not match live container",
		}
	}
	if req.Binding.AgentRunID != "" && target.RunID != req.Binding.AgentRunID {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "live container run_id does not match attempt binding",
		}
	}
	if req.Binding.AgentID != "" && target.AgentID != "" && target.AgentID != req.Binding.AgentID {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "live container agent_id does not match attempt binding",
		}
	}

	pinnedBinding := req.Binding
	pinnedBinding.ContainerID = target.ContainerID
	if pinnedBinding.AgentRunID == "" && target.RunID != "" {
		pinnedBinding.AgentRunID = target.RunID
	}

	mode := req.Mode
	if mode == "" {
		mode = mcpauth.ModeLogin
	}
	if !mcpauth.ValidMode(mode) {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  mcpauth.ErrConfigurationMismatch,
			Message:    "invalid mode",
		}
	}

	now := m.now()
	deadline := req.Deadline.UTC()
	maxDeadline := now.Add(mcpauth.AttemptTTL)
	if deadline.IsZero() || deadline.After(maxDeadline) {
		deadline = maxDeadline
	}
	if !deadline.After(now) {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrExpired,
			Message:    "attempt deadline has already elapsed",
		}
	}

	key := exclusivityKey(pinnedBinding)

	// Fast path: idempotency and exclusivity check under manager mutex.
	m.mu.Lock()
	m.pruneExpiredReceiptsLocked(now)
	if existing, ok := m.sessions[pinnedBinding.AttemptID]; ok {
		m.mu.Unlock()
		existing.mu.Lock()
		defer existing.mu.Unlock()
		if !bindingMatches(existing.binding, pinnedBinding) {
			return nil, &mcpauth.BrokerError{
				StatusCode: http.StatusConflict,
				ErrorCode:  mcpauth.ErrConfigurationMismatch,
				Message:    "attempt binding mismatch",
			}
		}
		r := existing.receiptLocked()
		return &r, nil
	}
	if activeID, busy := m.active[key]; busy && activeID != pinnedBinding.AttemptID {
		if activeSess, ok := m.sessions[activeID]; ok {
			activeSess.mu.Lock()
			stillActive := !activeSess.state.IsTerminal() && activeSess.expiresAt.After(now)
			activeSess.mu.Unlock()
			if stillActive {
				m.mu.Unlock()
				return nil, &mcpauth.BrokerError{
					StatusCode: http.StatusConflict,
					ErrorCode:  mcpauth.ErrBusy,
					Message:    "another MCP auth attempt is already active for this container and server",
				}
			}
		}
		delete(m.active, key)
	}

	// Reserve the exclusivity slot before running container checks/exec so
	// concurrent Start calls cannot race.
	initialState := mcpauth.StateStarting
	if mode == mcpauth.ModeCheck {
		initialState = mcpauth.StateChecking
	}
	sessCtx, cancel := context.WithDeadline(context.Background(), deadline)
	sess := &mcpAuthSession{
		binding:      pinnedBinding,
		target:       target,
		mode:         mode,
		state:        initialState,
		eventSeq:     1,
		callbackPort: pinnedBinding.ExpectedCallbackPort,
		expiresAt:    deadline,
		cancelFunc:   cancel,
	}
	m.sessions[pinnedBinding.AttemptID] = sess
	m.active[key] = pinnedBinding.AttemptID
	m.mu.Unlock()

	// Verify live container & pinned Claude version before starting login/check.
	if !m.executor.ContainerExists(ctx, target) {
		m.failSession(sess, key, mcpauth.ErrPlacementChanged)
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "target container is no longer running",
		}
	}

	verCtx, verCancel := context.WithTimeout(sessCtx, 10*time.Second)
	_, verOut, verErr := m.executor.RunExec(verCtx, target, req.Binding.ProcessNonce, m.adapter.VersionCommandArgv())
	verCancel()
	if verErr != nil {
		m.failSession(sess, key, mcpauth.ErrUnsupportedClient)
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusUnprocessableEntity,
			ErrorCode:  mcpauth.ErrUnsupportedClient,
			Message:    "unable to verify Claude Code version",
		}
	}
	if err := m.adapter.ValidateVersion(verOut); err != nil {
		m.failSession(sess, key, mcpauth.ErrUnsupportedClient)
		if be, ok := err.(*mcpauth.BrokerError); ok {
			be.StatusCode = http.StatusUnprocessableEntity
			return nil, be
		}
		return nil, err
	}

	if mode == mcpauth.ModeCheck {
		go m.runHealthCheck(sessCtx, sess, key)
	} else {
		argv, err := m.adapter.LoginCommandArgv(req.Binding.ServerName)
		if err != nil {
			m.failSession(sess, key, mcpauth.ErrConfigurationMismatch)
			return nil, err
		}
		proc, err := m.executor.StartLoginPTY(sessCtx, target, req.Binding.ProcessNonce, argv)
		if err != nil {
			m.failSession(sess, key, mcpauth.ErrLoginFailed)
			return nil, &mcpauth.BrokerError{
				StatusCode: http.StatusBadGateway,
				ErrorCode:  mcpauth.ErrLoginFailed,
				Message:    "failed to start private login PTY",
			}
		}
		sess.mu.Lock()
		sess.loginProc = proc
		sess.mu.Unlock()
		go m.superviseLoginPTY(sessCtx, sess, key, proc)
	}

	sess.mu.Lock()
	receipt := sess.receiptLocked()
	sess.mu.Unlock()
	return &receipt, nil
}

func (m *MCPAuthManager) failSession(sess *mcpAuthSession, key mcpAuthExclusivityKey, code mcpauth.ErrorCode) {
	now := m.now()
	sess.mu.Lock()
	if !sess.state.IsTerminal() {
		sess.state = mcpauth.StateFailed
		c := code
		sess.errorCode = &c
		sess.eventSeq++
		sess.terminalAt = &now
		sess.clearAuthURLLocked()
		if sess.cancelFunc != nil {
			sess.cancelFunc()
		}
	}
	sess.mu.Unlock()
	m.releaseActiveKey(key, sess.binding.AttemptID)
}

func (m *MCPAuthManager) superviseLoginPTY(ctx context.Context, sess *mcpAuthSession, key mcpAuthExclusivityKey, proc mcpAuthLoginProcess) {
	var buf bytes.Buffer
	sawURL := false
	readDone := make(chan struct{})

	// Read bounded PTY output, extract only the terminated OAuth authorization
	// URL (with idle/EOF fallback), and discard raw bytes on exit.
	chunkCh := make(chan []byte, 8)
	go func() {
		defer close(chunkCh)
		tmp := make([]byte, 4096)
		r := proc.Output()
		for {
			n, err := r.Read(tmp)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, tmp[:n])
				chunkCh <- cp
			}
			if err != nil {
				return
			}
		}
	}()

	tryExtract := func(allowEOF bool) {
		if sawURL || buf.Len() == 0 {
			return
		}
		if parsed, ok := m.adapter.ExtractAuthorizationURLWithOptions(buf.String(), harness.ExtractAuthURLOptions{
			ExpectedCallbackPort: sess.binding.ExpectedCallbackPort,
			AllowEOF:             allowEOF,
		}); ok {
			sawURL = true
			sess.mu.Lock()
			if sess.state == mcpauth.StateStarting {
				sess.state = mcpauth.StateAwaitingAuthorization
				sess.authURL = parsed
				if parsed.CallbackPort > 0 {
					sess.callbackPort = parsed.CallbackPort
				}
				sess.eventSeq++
			}
			sess.mu.Unlock()
		}
	}

	go func() {
		defer close(readDone)
		var idleTimer *time.Timer
		var idleCh <-chan time.Time
		stopIdle := func() {
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleCh = nil
			}
		}
		defer stopIdle()

		for {
			select {
			case chunk, ok := <-chunkCh:
				if !ok {
					stopIdle()
					tryExtract(true)
					return
				}
				if buf.Len() < mcpAuthMaxCaptureBytes {
					remaining := mcpAuthMaxCaptureBytes - buf.Len()
					if len(chunk) > remaining {
						buf.Write(chunk[:remaining])
					} else {
						buf.Write(chunk)
					}
				}
				tryExtract(false)
				if sawURL {
					stopIdle()
				} else {
					if idleTimer == nil {
						idleTimer = time.NewTimer(250 * time.Millisecond)
					} else {
						stopIdle()
						idleTimer.Reset(250 * time.Millisecond)
					}
					idleCh = idleTimer.C
				}
			case <-idleCh:
				idleCh = nil
				tryExtract(true)
			}
		}
	}()

	// Monitor context deadline/cancellation and container disappearance.
	waitDone := make(chan struct{})
	var exitCode int
	var waitErr error
	go func() {
		exitCode, waitErr = proc.Wait()
		close(waitDone)
	}()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	terminatedByCtx := false
	containerGone := false

	for {
		select {
		case <-waitDone:
			goto finished
		case <-ctx.Done():
			terminatedByCtx = true
			termCtx, termCancel := context.WithTimeout(context.Background(), 5*time.Second)
			proc.Terminate(termCtx)
			termCancel()
			<-waitDone
			goto finished
		case <-ticker.C:
			if !m.executor.ContainerExists(context.Background(), sess.target) {
				containerGone = true
				termCtx, termCancel := context.WithTimeout(context.Background(), 5*time.Second)
				proc.Terminate(termCtx)
				termCancel()
				<-waitDone
				goto finished
			}
		}
	}

finished:
	<-readDone
	// Copy bounded text for classification, then immediately zero/discard buffer.
	captured := buf.String()
	buf.Reset()

	now := m.now()
	sess.mu.Lock()
	sess.loginProc = nil
	sess.clearAuthURLLocked()

	if !sess.state.IsTerminal() {
		switch {
		case containerGone:
			ec := mcpauth.ErrPlacementChanged
			sess.state = mcpauth.StateFailed
			sess.errorCode = &ec
			sess.terminalAt = &now
			sess.eventSeq++
			sess.mu.Unlock()
			m.releaseActiveKey(key, sess.binding.AttemptID)
			return
		case terminatedByCtx:
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || !sess.expiresAt.After(now) {
				ec := mcpauth.ErrExpired
				sess.state = mcpauth.StateExpired
				sess.errorCode = &ec
			} else {
				ec := mcpauth.ErrCancelled
				sess.state = mcpauth.StateCancelled
				sess.errorCode = &ec
			}
			sess.terminalAt = &now
			sess.eventSeq++
			sess.mu.Unlock()
			m.releaseActiveKey(key, sess.binding.AttemptID)
			return
		default:
			if waitErr != nil && exitCode == 0 {
				exitCode = 1
			}
			nextState, ec := m.adapter.ClassifyLoginExit(exitCode, sawURL, captured)
			sess.state = nextState
			sess.errorCode = ec
			sess.eventSeq++
			if nextState.IsTerminal() {
				sess.terminalAt = &now
				sess.mu.Unlock()
				m.releaseActiveKey(key, sess.binding.AttemptID)
				return
			}
			// StateAuthorized: remain active until Check connection or deadline!
			go m.watchDeadline(ctx, sess, key)
		}
	}
	sess.mu.Unlock()
}

// watchDeadline ensures an authorized or verification_failed session expires
// promptly when its 300s hard deadline elapses.
func (m *MCPAuthManager) watchDeadline(ctx context.Context, sess *mcpAuthSession, key mcpAuthExclusivityKey) {
	<-ctx.Done()
	now := m.now()
	sess.mu.Lock()
	if !sess.state.IsTerminal() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || !sess.expiresAt.After(now) {
			ec := mcpauth.ErrExpired
			sess.state = mcpauth.StateExpired
			sess.errorCode = &ec
		} else {
			ec := mcpauth.ErrCancelled
			sess.state = mcpauth.StateCancelled
			sess.errorCode = &ec
		}
		sess.terminalAt = &now
		sess.clearAuthURLLocked()
		sess.eventSeq++
	}
	sess.mu.Unlock()
	m.releaseActiveKey(key, sess.binding.AttemptID)
}

func (m *MCPAuthManager) runHealthCheck(ctx context.Context, sess *mcpAuthSession, key mcpAuthExclusivityKey) {
	defer func() {
		sess.mu.Lock()
		sess.checkRunning = false
		sess.mu.Unlock()
	}()

	if !m.executor.ContainerExists(ctx, sess.target) {
		m.failSession(sess, key, mcpauth.ErrPlacementChanged)
		return
	}

	argv, err := m.adapter.HealthCheckCommandArgv(sess.binding.ServerName)
	if err != nil {
		m.failSession(sess, key, mcpauth.ErrConfigurationMismatch)
		return
	}

	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	exitCode, rawOutput, execErr := m.executor.RunExec(checkCtx, sess.target, sess.binding.ProcessNonce, argv)
	outcome := m.adapter.ClassifyHealthCheck(exitCode, rawOutput, sess.binding.ExpectedServerURL)

	now := m.now()
	sess.mu.Lock()
	defer func() {
		isTerm := sess.state.IsTerminal()
		sess.mu.Unlock()
		if isTerm {
			m.releaseActiveKey(key, sess.binding.AttemptID)
		}
	}()

	if sess.state.IsTerminal() {
		return
	}
	if !sess.expiresAt.After(now) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		ec := mcpauth.ErrExpired
		sess.state = mcpauth.StateExpired
		sess.errorCode = &ec
		sess.terminalAt = &now
		sess.eventSeq++
		return
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		ec := mcpauth.ErrCancelled
		sess.state = mcpauth.StateCancelled
		sess.errorCode = &ec
		sess.terminalAt = &now
		sess.eventSeq++
		return
	}
	if execErr != nil && outcome.State == mcpauth.StateReady {
		ec := mcpauth.ErrVerificationFailed
		outcome = harness.HealthCheckOutcome{State: mcpauth.StateVerificationFailed, ErrorCode: &ec}
	}

	if outcome.State == mcpauth.StateReady {
		sess.state = mcpauth.StateReady
		sess.errorCode = nil
		sess.verifiedAt = &now
		sess.terminalAt = &now
		sess.eventSeq++
		if sess.cancelFunc != nil {
			sess.cancelFunc()
		}
		return
	}

	if outcome.State == mcpauth.StateFailed {
		sess.state = mcpauth.StateFailed
		sess.errorCode = outcome.ErrorCode
		sess.terminalAt = &now
		sess.eventSeq++
		if sess.cancelFunc != nil {
			sess.cancelFunc()
		}
		return
	}

	// verification_failed: keep nonterminal so user sees
	// "Account connected; access not verified" and can retry check while deadline is valid.
	ec := mcpauth.ErrVerificationFailed
	if outcome.ErrorCode != nil {
		ec = *outcome.ErrorCode
	}
	sess.state = mcpauth.StateVerificationFailed
	sess.errorCode = &ec
	sess.eventSeq++
}

// GetStatus returns the sanitized broker receipt for an attempt.
func (m *MCPAuthManager) GetStatus(binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	now := m.now()
	m.mu.Lock()
	m.pruneExpiredReceiptsLocked(now)
	sess, ok := m.sessions[binding.AttemptID]
	m.mu.Unlock()
	if !ok {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrSessionLost,
			Message:    "attempt session not found in broker memory",
		}
	}

	sess.mu.Lock()
	if !bindingMatches(sess.binding, binding) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		}
	}
	isTerm := sess.state.IsTerminal()
	target := sess.target
	key := exclusivityKey(sess.binding)
	r := sess.receiptLocked()
	sess.mu.Unlock()

	if !isTerm && !m.executor.ContainerExists(context.Background(), target) {
		m.failSession(sess, key, mcpauth.ErrPlacementChanged)
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "pinned container is no longer running",
		}
	}
	return &r, nil
}

// GetAuthorizationLink returns the in-memory OAuth authorization URL for an
// attempt in state awaiting_authorization.
func (m *MCPAuthManager) GetAuthorizationLink(binding mcpauth.BrokerBinding) (*mcpauth.AuthorizationLinkResponse, error) {
	now := m.now()
	m.mu.Lock()
	m.pruneExpiredReceiptsLocked(now)
	sess, ok := m.sessions[binding.AttemptID]
	m.mu.Unlock()
	if !ok {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrSessionLost,
			Message:    "attempt session not found in broker memory",
		}
	}

	sess.mu.Lock()
	if !bindingMatches(sess.binding, binding) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		}
	}
	if sess.state == mcpauth.StateExpired || !sess.expiresAt.After(now) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrExpired,
			Message:    "attempt has expired",
		}
	}
	if sess.state != mcpauth.StateAwaitingAuthorization || sess.authURL == nil {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrBusy,
			Message:    "authorization link is not available in current state",
		}
	}
	target := sess.target
	key := exclusivityKey(sess.binding)
	resp := &mcpauth.AuthorizationLinkResponse{
		URL:            sess.authURL.URL,
		ExpiresAt:      sess.expiresAt,
		RequestedScope: sess.authURL.RequestedScope,
		AuthHost:       sess.authURL.AuthHost,
	}
	sess.mu.Unlock()

	if !m.executor.ContainerExists(context.Background(), target) {
		m.failSession(sess, key, mcpauth.ErrPlacementChanged)
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "pinned container is no longer running",
		}
	}
	return resp, nil
}

// TriggerCheck starts a native `claude mcp get` health check for an attempt in
// authorized or verification_failed state (idempotent if already checking).
func (m *MCPAuthManager) TriggerCheck(req mcpauth.BrokerCheckRequest) (*mcpauth.BrokerAttemptReceipt, error) {
	now := m.now()
	m.mu.Lock()
	m.pruneExpiredReceiptsLocked(now)
	sess, ok := m.sessions[req.Binding.AttemptID]
	m.mu.Unlock()
	if !ok {
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrSessionLost,
			Message:    "attempt session not found in broker memory",
		}
	}

	sess.mu.Lock()
	if !bindingMatches(sess.binding, req.Binding) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		}
	}
	if sess.state == mcpauth.StateExpired || !sess.expiresAt.After(now) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrExpired,
			Message:    "attempt has expired",
		}
	}
	target := sess.target
	key := exclusivityKey(sess.binding)
	sess.mu.Unlock()

	if !m.executor.ContainerExists(context.Background(), target) {
		m.failSession(sess, key, mcpauth.ErrPlacementChanged)
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "pinned container is no longer running",
		}
	}

	sess.mu.Lock()
	if !bindingMatches(sess.binding, req.Binding) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		}
	}
	if sess.state == mcpauth.StateExpired || !sess.expiresAt.After(now) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrExpired,
			Message:    "attempt has expired",
		}
	}
	if sess.state == mcpauth.StateChecking {
		r := sess.receiptLocked()
		sess.mu.Unlock()
		return &r, nil
	}
	if !sess.state.CanCheck() {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrBusy,
			Message:    "attempt cannot be checked in current state",
		}
	}
	sess.state = mcpauth.StateChecking
	sess.errorCode = nil
	sess.eventSeq++
	sess.checkRunning = true
	deadline := sess.expiresAt
	if !req.Deadline.IsZero() && req.Deadline.Before(deadline) {
		deadline = req.Deadline.UTC()
	}
	checkCtx, cancel := context.WithDeadline(context.Background(), deadline)
	prevCancel := sess.cancelFunc
	sess.cancelFunc = func() {
		cancel()
		if prevCancel != nil {
			prevCancel()
		}
	}
	r := sess.receiptLocked()
	sess.mu.Unlock()

	go m.runHealthCheck(checkCtx, sess, key)
	return &r, nil
}

// Cancel terminates an active attempt and its container-side process.
// If the attempt is already terminal (e.g. ready), returns current receipt
// without rewriting it.
func (m *MCPAuthManager) Cancel(binding mcpauth.BrokerBinding) (*mcpauth.BrokerAttemptReceipt, error) {
	now := m.now()
	m.mu.Lock()
	m.pruneExpiredReceiptsLocked(now)
	sess, ok := m.sessions[binding.AttemptID]
	m.mu.Unlock()
	if !ok {
		// Best-effort container cleanup by nonce if we have container info?
		// Without an active session record, return 410 session_lost.
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusGone,
			ErrorCode:  mcpauth.ErrSessionLost,
			Message:    "attempt session not found in broker memory",
		}
	}

	sess.mu.Lock()
	if !bindingMatches(sess.binding, binding) {
		sess.mu.Unlock()
		return nil, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		}
	}
	if sess.state.IsTerminal() {
		r := sess.receiptLocked()
		sess.mu.Unlock()
		return &r, nil
	}
	ec := mcpauth.ErrCancelled
	sess.state = mcpauth.StateCancelled
	sess.errorCode = &ec
	sess.terminalAt = &now
	sess.clearAuthURLLocked()
	sess.eventSeq++
	cancelFn := sess.cancelFunc
	proc := sess.loginProc
	key := exclusivityKey(sess.binding)
	attemptID := sess.binding.AttemptID
	r := sess.receiptLocked()
	sess.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	if proc != nil {
		termCtx, termCancel := context.WithTimeout(context.Background(), 5*time.Second)
		proc.Terminate(termCtx)
		termCancel()
	}
	m.releaseActiveKey(key, attemptID)
	return &r, nil
}

// --- Production Docker executor ---

type dockerMCPAuthExecutor struct{}

func (e *dockerMCPAuthExecutor) ContainerExists(ctx context.Context, target mcpAuthTarget) bool {
	if !isDockerCompatibleRuntime(target.RuntimeCmd) || target.ContainerID == "" {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, target.RuntimeCmd, "inspect", "-f", "{{.State.Running}}", target.ContainerID)
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func dockerMCPAuthExecArgs(target mcpAuthTarget, nonce string, argv []string) []string {
	args := []string{"exec"}
	if target.ExecUser != "" {
		args = append(args, "--user", target.ExecUser)
	}
	if target.WorkDir != "" {
		args = append(args, "-w", target.WorkDir)
	}
	args = append(args, "-e", envpolicy.HookSuppressEnvVar+"=1")
	if nonce != "" {
		args = append(args, "-e", mcpAuthNonceEnvVar+"="+nonce)
	}
	args = append(args, target.ContainerID)
	args = append(args, argv...)
	return args
}

func dockerMCPAuthLoginPTYArgs(target mcpAuthTarget, nonce string, argv []string) []string {
	args := []string{"exec", "-it"}
	if target.ExecUser != "" {
		args = append(args, "--user", target.ExecUser)
	}
	if target.WorkDir != "" {
		args = append(args, "-w", target.WorkDir)
	}
	args = append(args, "-e", envpolicy.HookSuppressEnvVar+"=1")
	if nonce != "" {
		args = append(args, "-e", mcpAuthNonceEnvVar+"="+nonce)
	}
	args = append(args, target.ContainerID)
	args = append(args, argv...)
	return args
}

func (e *dockerMCPAuthExecutor) RunExec(ctx context.Context, target mcpAuthTarget, nonce string, argv []string) (int, string, error) {
	args := dockerMCPAuthExecArgs(target, nonce, argv)

	cmd := exec.CommandContext(ctx, target.RuntimeCmd, args...)
	var out limitedBuffer
	out.limit = mcpAuthMaxCaptureBytes
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
			err = nil
		}
	}
	return exitCode, out.String(), err
}

func (e *dockerMCPAuthExecutor) StartLoginPTY(ctx context.Context, target mcpAuthTarget, nonce string, argv []string) (mcpAuthLoginProcess, error) {
	args := dockerMCPAuthLoginPTYArgs(target, nonce, argv)

	// Do not bind cmd to ctx via exec.CommandContext so Terminate can clean up
	// the container-side process before closing PTY / signaling host docker exec.
	cmd := exec.Command(target.RuntimeCmd, args...)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 200})
	if err != nil {
		return nil, fmt.Errorf("start login PTY: %w", err)
	}
	return &dockerLoginPTYProcess{
		cmd:    cmd,
		ptmx:   ptmx,
		target: target,
		nonce:  nonce,
	}, nil
}

type dockerLoginPTYProcess struct {
	cmd      *exec.Cmd
	ptmx     *os.File
	target   mcpAuthTarget
	nonce    string
	termOnce sync.Once
}

func (p *dockerLoginPTYProcess) Output() io.Reader {
	return p.ptmx
}

func (p *dockerLoginPTYProcess) Wait() (int, error) {
	err := p.cmd.Wait()
	_ = p.ptmx.Close()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

func (p *dockerLoginPTYProcess) Terminate(ctx context.Context) {
	p.termOnce.Do(func() {
		// 1. Kill the container-side process by nonce + cmdline + start_time
		// so we never leave an orphaned `claude mcp login` listener behind.
		cleanupContainerMCPAuthProcess(ctx, p.target, p.nonce)
		// 2. Close PTY master (triggers SIGHUP).
		if p.ptmx != nil {
			_ = p.ptmx.Close()
		}
		// 3. Signal host docker exec process if still alive.
		if p.cmd != nil && p.cmd.Process != nil && p.cmd.ProcessState == nil {
			_ = p.cmd.Process.Signal(syscall.SIGTERM)
		}
	})
}

// cleanupContainerMCPAuthProcess identifies and signals the container-side
// `claude mcp` process owning nonce, using the same causal identity discipline
// as cleanupContainerAttach (nonce in /proc/<pid>/environ + cmdline match +
// start_time verification).
func cleanupContainerMCPAuthProcess(ctx context.Context, target mcpAuthTarget, nonce string) {
	if nonce == "" || !isDockerCompatibleRuntime(target.RuntimeCmd) || target.ContainerID == "" {
		return
	}
	// Validate nonce is strictly hex/UUID characters before shell interpolation.
	for _, r := range nonce {
		isHexOrDash := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-'
		if !isHexOrDash {
			return
		}
	}
	findScript := `found=""
for p in /proc/[0-9]*/environ; do
  pid="${p#/proc/}"
  pid="${pid%%/*}"
  if grep -qz '` + mcpAuthNonceEnvVar + `=` + nonce + `' "$p" 2>/dev/null; then
    cmd=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null)
    case "$cmd" in
      *claude*mcp*)
        if [ -n "$found" ]; then
          echo "AMBIGUOUS"
          exit 0
        fi
        found="$pid"
        ;;
    esac
  fi
done
if [ -z "$found" ]; then
  echo ""
  exit 0
fi
stat=$(cat /proc/$found/stat 2>/dev/null) || { echo ""; exit 0; }
rest="${stat##*) }"
stime=$(echo "$rest" | cut -d' ' -f20)
[ -n "$stime" ] && echo "$found $stime"`

	args := []string{"exec"}
	if target.ExecUser != "" {
		args = append(args, "--user", target.ExecUser)
	}
	args = append(args, target.ContainerID, "sh", "-c", findScript)
	out, err := exec.CommandContext(ctx, target.RuntimeCmd, args...).Output()
	if err != nil {
		return
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "AMBIGUOUS" {
		slog.Warn("MCP auth container cleanup skipped: multiple processes matched nonce", "container_id", target.ContainerID)
		return
	}
	parts := strings.SplitN(trimmed, " ", 2)
	if len(parts) != 2 {
		return
	}
	pid, startTime, err := validateCleanupIdentifiers(parts[0], parts[1])
	if err != nil {
		return
	}

	killScript := `grep -qz '` + mcpAuthNonceEnvVar + `=` + nonce + `' /proc/` + pid + `/environ 2>/dev/null || exit 0
cmd=$(tr '\0' ' ' < /proc/` + pid + `/cmdline 2>/dev/null) || exit 0
case "$cmd" in
  *claude*mcp*) ;;
  *) exit 0 ;;
esac
stat=$(cat /proc/` + pid + `/stat 2>/dev/null) || exit 0
rest="${stat##*) }"
current=$(echo "$rest" | cut -d' ' -f20)
if [ "$current" = "` + startTime + `" ]; then
  kill -TERM ` + pid + ` 2>/dev/null
fi`

	killArgs := []string{"exec"}
	if target.ExecUser != "" {
		killArgs = append(killArgs, "--user", target.ExecUser)
	}
	killArgs = append(killArgs, target.ContainerID, "sh", "-c", killScript)
	_ = exec.CommandContext(ctx, target.RuntimeCmd, killArgs...).Run()
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}
