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
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

const (
	// messagePolicyGateUnavailableCode is the HTTP 503 error code returned by
	// gated outbound dispatch while startup cleanup/activation audit is failing.
	messagePolicyGateUnavailableCode = "message_policy_gate_unavailable"

	// messagePolicyStartupCheckKey is the non-critical /healthz check key
	// reporting degraded message-policy startup cleanup state.
	messagePolicyStartupCheckKey = "message_policy_gate"

	// Exponential backoff bounds for retrying failed startup cleanup.
	messagePolicyStartupRetryInitial = 5 * time.Second
	messagePolicyStartupRetryMax     = 5 * time.Minute

	// messagePolicyStartupCleanupDefaultTimeout bounds each synchronous startup
	// cleanup / activation-audit attempt so a blocked advisory lock or hung DB
	// connection cannot prevent hub.New from returning (O2 / arch e6a3a153 #1).
	messagePolicyStartupCleanupDefaultTimeout = 30 * time.Second
)

func (s *Server) effectiveMessagePolicyStartupTimeout() time.Duration {
	if s != nil && s.messagePolicyGate.startupCleanupTimeout > 0 {
		return s.messagePolicyGate.startupCleanupTimeout
	}
	return messagePolicyStartupCleanupDefaultTimeout
}

// runMessagePolicyStartupCleanup runs one-time D-3 flag-fold activation
// auditing during Hub startup, before initMessagePolicyGate and registerRoutes.
// (Legacy old-format policy deletion runs earlier in entc.AutoMigrate before
// message_policies.chain is tightened to NOT NULL.)
//
// Per R-C/R-F/R-D design:
//   - Never prevents the Hub from starting: on failure, logs loudly, increments
//     the startup cleanup error counter, marks startupFailed=true (surfacing
//     degraded health/readiness and failing gated dispatch closed with HTTP 503
//     when hub.message_policies is enabled), and starts a background exponential
//     backoff retry loop (5s doubling, capped at 5m) that clears startupFailed
//     once the idempotent transaction commits cleanly.
func (s *Server) runMessagePolicyStartupCleanup(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	attemptCtx, cancel := context.WithTimeout(ctx, s.effectiveMessagePolicyStartupTimeout())
	defer cancel()
	if err := s.tryMessagePolicyStartupCleanup(attemptCtx); err != nil {
		s.recordMessagePolicyStartupFailure(err)
		s.startMessagePolicyStartupRetryLoop()
		return
	}
	s.markMessagePolicyStartupSucceeded()
}

func (s *Server) tryMessagePolicyStartupCleanup(ctx context.Context) error {
	activated, err := s.store.AuditFlagFoldedMessagePolicies(ctx)
	if err != nil {
		return fmt.Errorf("audit flag-folded message policies: %w", err)
	}
	if activated > 0 {
		slog.Info("message policy flag-fold activated previously-gated chain policies",
			"activated_count", activated,
		)
	}
	return nil
}

func (s *Server) markMessagePolicyStartupSucceeded() {
	rt := &s.messagePolicyGate
	rt.startupFailed.Store(false)
	rt.startupErr.Store(nil)
	rt.startupReady.Store(true)
}

func (s *Server) recordMessagePolicyStartupFailure(err error) {
	rt := &s.messagePolicyGate
	msg := err.Error()
	rt.startupErr.Store(&msg)
	rt.startupReady.Store(false)
	rt.startupFailed.Store(true)
	rt.startupCleanupErrCount.Add(1)
	s.recordMessagePolicyStartupCleanupError()
	slog.Error("message policy startup cleanup failed; gated dispatch will fail closed until retry succeeds",
		"error", err,
	)
}

func (s *Server) startMessagePolicyStartupRetryLoop() {
	rt := &s.messagePolicyGate
	rt.mu.Lock()
	if rt.stopped || rt.startupRetryCancel != nil {
		rt.mu.Unlock()
		return
	}
	retryCtx, cancel := context.WithCancel(context.Background())
	rt.startupRetryCtx = retryCtx
	rt.startupRetryCancel = cancel
	initial := rt.startupRetryInitial
	if initial <= 0 {
		initial = messagePolicyStartupRetryInitial
	}
	maxDelay := rt.startupRetryMax
	if maxDelay <= 0 {
		maxDelay = messagePolicyStartupRetryMax
	}
	rt.startupRetryWG.Add(1)
	rt.mu.Unlock()

	go func() {
		defer rt.startupRetryWG.Done()
		delay := initial
		for {
			timer := time.NewTimer(delay)
			select {
			case <-retryCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			attemptCtx, attemptCancel := context.WithTimeout(retryCtx, s.effectiveMessagePolicyStartupTimeout())
			err := s.tryMessagePolicyStartupCleanup(attemptCtx)
			attemptCancel()
			if err != nil {
				if retryCtx.Err() != nil {
					return
				}
				s.recordMessagePolicyStartupFailure(err)
				delay *= 2
				if delay > maxDelay {
					delay = maxDelay
				}
				continue
			}

			s.markMessagePolicyStartupSucceeded()
			slog.Info("message policy startup cleanup retry succeeded; gated dispatch resumed")
			return
		}
	}()
}

func (s *Server) messagePolicyStartupFailed() bool {
	if s == nil {
		return false
	}
	return s.messagePolicyGate.startupFailed.Load()
}

// checkMessagePolicyStartupHealth surfaces a failed message-policy startup
// cleanup in /healthz checks (non-critical: degraded, never prevents Hub
// startup).
func (s *Server) checkMessagePolicyStartupHealth(checks map[string]string) {
	if !s.messagePolicyStartupFailed() {
		return
	}
	checks[messagePolicyStartupCheckKey] = "degraded: startup cleanup pending retry"
}

// messagePolicyGateDegraded reports whether /readyz should include non-failing
// degraded detail for the message-policy gate (startup cleanup has not
// succeeded and hub.message_policies is enabled). /readyz MUST stay HTTP 200
// so Kubernetes startupProbe/readinessProbe do not restart or isolate the Hub
// while operators mitigate or background retry recovers (arch e6a3a153 #1).
func (s *Server) messagePolicyGateDegraded() bool {
	return s.messagePolicyStartupFailed() && s.experimentEnabled(experiments.MessagePolicies)
}
