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
	"net"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// A cross-node dispatch runs on the node that holds the broker connection, and
// the node that took the request reads the outcome from the broker_dispatch
// row. When the broker answers with an HTTP error status, the executing node
// writes that answer into the failed row's result column as a broker error
// envelope, so the originating node can return the same typed error a direct
// dispatch returns.

// dispatchBrokerError is the broker's HTTP error answer as carried on a
// failed broker_dispatch row. Body, Status and RetryAfter are authoritative;
// Code is the body's error.code, copied for readers of the row and never
// used to rebuild the error.
type dispatchBrokerError struct {
	Status     int    `json:"status"`
	Code       string `json:"code,omitempty"`
	Body       string `json:"body"`
	RetryAfter string `json:"retryAfter,omitempty"`
}

// dispatchFailureEnvelope is the JSON shape of a failed row's result. It
// carries the typed failures the originating node's callers act on:
//   - BrokerError is the broker's HTTP error answer;
//   - EnvStillMissing is the requirements of an *ErrEnvStillMissing (a
//     finalize that still lacks required env keys);
//   - HubErrors names the hub sentinel errors in the executing node's error
//     chain (see dispatchHubSentinels), such as a delete holding the row;
//   - AgentDeleted reports a queued start or restart refused because the
//     agent is soft-deleted (errQueuedStartAgentDeleted, ptone/scion#4182);
//     it is rebuilt alongside HubErrors;
//   - SecretResolution reports a start, restart, create or finalize_env
//     the executing node stopped because the agent's secrets could not be
//     resolved, or its stored environment settings could not be read
//     (*secretResolutionError); the verb is rebuilt from the op and the
//     source from SecretResolutionSource.
//
// They are rebuilt in that order of precedence, after SecretResolution.
type dispatchFailureEnvelope struct {
	BrokerError     *dispatchBrokerError           `json:"brokerError,omitempty"`
	EnvStillMissing *RemoteEnvRequirementsResponse `json:"envStillMissing,omitempty"`
	HubErrors       []string                       `json:"hubErrors,omitempty"`
	// RuntimeTargetRefusal is a Hub flat Runtime Broker refusal raised by
	// the executing node's dispatcher backstop, rebuilt as the typed
	// *RuntimeTargetRefusal on the requesting node.
	RuntimeTargetRefusal *dispatchRuntimeTargetRefusal `json:"runtimeTargetRefusal,omitempty"`
	// AgentDeleted is set when errQueuedStartAgentDeleted is in the
	// executing node's error chain.
	AgentDeleted bool `json:"agentDeleted,omitempty"`
	// IdentityNotMapped is the hub's identity_not_mapped refusal from the
	// broker's service account report, raised by the executing node's
	// dispatcher (ptone/scion#3329 phase 4b), rebuilt as the typed
	// *identityNotMappedPrecheck on the requesting node.
	IdentityNotMapped *dispatchIdentityNotMapped `json:"identityNotMapped,omitempty"`
	// SecretResolution is set when a *secretResolutionError is in the
	// executing node's error chain. Only the marker travels: the backend
	// error stays in the executing node's log, and the requesting node
	// rebuilds the fixed message from the row's op.
	SecretResolution bool `json:"secretResolution,omitempty"`
	// SecretResolutionSource is the error's Source when it is not the
	// secret backend ("env_settings"); empty means secrets. A node that
	// does not know the field rebuilds the secrets message.
	SecretResolutionSource string `json:"secretResolutionSource,omitempty"`
	// AgentIdleSuspending carries a pre-dispatch *errAgentIdleSuspending from
	// the owning hub (e.g. local in-memory auto-suspend tracker or held agent)
	// so the originating hub maps it to 409 or triggers auto-wake instead of
	// returning 500.
	AgentIdleSuspending *dispatchAgentIdleSuspending `json:"agentIdleSuspending,omitempty"`
	// DeliveryMarkFailed carries a pre-dispatch *errDeliveryMarkFailed message
	// so callers preserve isPreDispatchDeliveryError classification.
	DeliveryMarkFailed string `json:"deliveryMarkFailed,omitempty"`
	// AgentNotMessageable carries a pre-dispatch *errAgentNotMessageable (shell
	// execution container or Docker check) so callers preserve non-retryable
	// classification.
	AgentNotMessageable *dispatchAgentRef `json:"agentNotMessageable,omitempty"`
}

type dispatchAgentIdleSuspending struct {
	AgentID       string `json:"agentId,omitempty"`
	AgentSlug     string `json:"agentSlug,omitempty"`
	Phase         string `json:"phase,omitempty"`
	ClaimActive   bool   `json:"claimActive,omitempty"`
	SuspendReason string `json:"suspendReason,omitempty"`
}

type dispatchAgentRef struct {
	AgentID   string `json:"agentId,omitempty"`
	AgentSlug string `json:"agentSlug,omitempty"`
	// DockerCheck keeps the refusal text for a Docker check.
	DockerCheck bool `json:"dockerCheck,omitempty"`
}

// dispatchIdentityNotMapped is the wire form of an
// *identityNotMappedPrecheck.
type dispatchIdentityNotMapped struct {
	Account   string `json:"account"`
	Profile   string `json:"profile"`
	Broker    string `json:"broker,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// CloudRun, Agent and Mode carry a Cloud Run refusal
	// (identityNotMappedPrecheck.CloudRun), which has no Account.
	CloudRun string `json:"cloudRun,omitempty"`
	Agent    string `json:"agent,omitempty"`
	Mode     string `json:"mode,omitempty"`
}

// dispatchRuntimeTargetRefusal is the wire form of a *RuntimeTargetRefusal.
type dispatchRuntimeTargetRefusal struct {
	Code    string                 `json:"code"`
	Status  int                    `json:"status"`
	Message string                 `json:"message"`
	Details map[string]interface{} `json:"details,omitempty"`
}

// dispatchHubSentinels are the hub sentinel errors the HTTP handlers answer
// with their own status when a dispatch fails with them, keyed by the name
// recorded on a failed row. An unknown name read from a row is ignored.
var dispatchHubSentinels = []struct {
	name string
	err  error
}{
	{"delete_in_progress", store.ErrDeleteInProgress},
	{"launch_invalid_phase", ErrLaunchInvalidPhase},
	{"broker_lacks_home_files", ErrBrokerLacksHomeFiles},
	{"broker_lacks_github_token_installation_only", ErrBrokerLacksGitHubTokenInstallationOnly},
	{"home_files_env_gather_deferred", ErrHomeFilesEnvGatherDeferred},
	{"home_files_create_not_deferrable", ErrHomeFilesCreateNotDeferrable},
	{"start_broker_not_connected", errStartBrokerNotConnected},
	{"start_request_not_sent", errStartRequestNotSent},
	{"start_run_not_begun", errStartRunNotBegun},
	{"broker_record_unreadable", errBrokerRecordUnreadable},
}

// messageDispatchHubSentinels are sentinel errors carried only for cross-node
// "message" dispatches so lifecycle op classification (such as start/create
// rollback vs unknown-outcome handling) is unchanged.
var messageDispatchHubSentinels = []struct {
	name string
	err  error
}{
	{"broker_timeout", ErrBrokerTimeout},
	{"message_deferred", ErrMessageDeferred},
	{"deadline_exceeded", context.DeadlineExceeded},
}

// dispatchHubError is a failure the executing node returned with hub
// sentinel errors in its chain, rebuilt on the originating node: the
// original error text, matching the same sentinels under errors.Is.
type dispatchHubError struct {
	msg       string
	sentinels []error
}

func (e *dispatchHubError) Error() string   { return e.msg }
func (e *dispatchHubError) Unwrap() []error { return e.sentinels }

// dispatchFailureResult returns the result to record on a failed dispatch row
// for execErr: an envelope carrying the broker's HTTP error answer, the
// still-missing env requirements and/or the hub sentinels
// (dispatchHubSentinels) found in execErr's chain, else "". The
// broker body is cut to maxBrokerErrorBodyBytes, the same bound the HTTP
// transport applies when it reads an error body.
func dispatchFailureResult(execErr error) string {
	return dispatchFailureResultForOp("", execErr)
}

func dispatchFailureResultForOp(op string, execErr error) string {
	var env dispatchFailureEnvelope
	var se *brokerStatusError
	if errors.As(execErr, &se) && isHTTPErrorStatus(se.StatusCode) {
		env.BrokerError = &dispatchBrokerError{
			Status:     se.StatusCode,
			Code:       se.brokerErrorCode(),
			Body:       cutBrokerErrorBody(se.Body),
			RetryAfter: se.RetryAfter,
		}
	}
	var missing *ErrEnvStillMissing
	if errors.As(execErr, &missing) && hasEnvNeeds(missing.Requirements) {
		env.EnvStillMissing = missing.Requirements
	}
	for _, hs := range dispatchHubSentinels {
		if errors.Is(execErr, hs.err) {
			env.HubErrors = append(env.HubErrors, hs.name)
		}
	}
	if op == brokerDispatchOpMessage {
		for _, hs := range messageDispatchHubSentinels {
			if errors.Is(execErr, hs.err) {
				env.HubErrors = append(env.HubErrors, hs.name)
			}
		}
	}
	if !errors.Is(execErr, errStartRequestNotSent) {
		var opErr *net.OpError
		if errors.As(execErr, &opErr) && opErr.Op == "dial" {
			env.HubErrors = append(env.HubErrors, "start_request_not_sent")
		}
	}
	var refusal *RuntimeTargetRefusal
	if errors.As(execErr, &refusal) {
		env.RuntimeTargetRefusal = &dispatchRuntimeTargetRefusal{
			Code: refusal.Code, Status: refusal.Status, Message: refusal.Message, Details: refusal.Details,
		}
	}
	if errors.Is(execErr, errQueuedStartAgentDeleted) {
		env.AgentDeleted = true
	}
	var precheck *identityNotMappedPrecheck
	if errors.As(execErr, &precheck) && precheck != nil {
		env.IdentityNotMapped = &dispatchIdentityNotMapped{
			Account: precheck.Account, Profile: precheck.Profile, Broker: precheck.Broker, Namespace: precheck.Namespace,
			CloudRun: precheck.CloudRun, Agent: precheck.Agent, Mode: precheck.Mode,
		}
	}
	if isSecretResolutionError(execErr) {
		env.SecretResolution = true
		env.SecretResolutionSource = string(secretResolutionSourceOf(execErr))
	}
	if op == brokerDispatchOpMessage {
		var idleErr *errAgentIdleSuspending
		if errors.As(execErr, &idleErr) && idleErr != nil {
			d := &dispatchAgentIdleSuspending{
				ClaimActive:   idleErr.claimActive,
				SuspendReason: string(idleErr.suspendReason),
			}
			if idleErr.agent != nil {
				d.AgentID = idleErr.agent.ID
				d.AgentSlug = idleErr.agent.Slug
				d.Phase = idleErr.agent.Phase
				if d.SuspendReason == "" {
					d.SuspendReason = idleErr.agent.SuspendReason
				}
			}
			env.AgentIdleSuspending = d
		}
		var markErr *errDeliveryMarkFailed
		if errors.As(execErr, &markErr) && markErr != nil {
			env.DeliveryMarkFailed = markErr.Error()
		}
		var notMsgErr *errAgentNotMessageable
		if errors.As(execErr, &notMsgErr) && notMsgErr != nil {
			ref := &dispatchAgentRef{}
			if notMsgErr.agent != nil {
				ref.AgentID = notMsgErr.agent.ID
				ref.AgentSlug = notMsgErr.agent.Slug
				ref.DockerCheck = notMsgErr.agent.IsDockerCheck()
			}
			env.AgentNotMessageable = ref
		}
	}
	if env.BrokerError == nil && env.EnvStillMissing == nil && len(env.HubErrors) == 0 && env.RuntimeTargetRefusal == nil &&
		!env.AgentDeleted && env.IdentityNotMapped == nil && !env.SecretResolution &&
		env.AgentIdleSuspending == nil && env.DeliveryMarkFailed == "" && env.AgentNotMessageable == nil {
		return ""
	}
	out, err := json.Marshal(env)
	if err != nil {
		return ""
	}
	return string(out)
}

// dispatchFailureError returns the error for a failed dispatch row. When the
// row carries a valid envelope the typed failure is rebuilt and wrapped, so
// errors.As and errors.Is find the same *brokerStatusError,
// *ErrEnvStillMissing or hub sentinel a direct dispatch returns. Otherwise
// the row's error text is returned, as before.
func dispatchFailureError(d *store.BrokerDispatch) error {
	env := decodeDispatchFailure(d.Result)
	if env != nil && env.SecretResolution {
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &secretResolutionError{
			Verb:   secretResolutionVerb(d.Op),
			Source: resolutionSource(env.SecretResolutionSource),
		})
	}
	if env != nil && env.RuntimeTargetRefusal != nil && env.RuntimeTargetRefusal.Code != "" {
		r := env.RuntimeTargetRefusal
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &RuntimeTargetRefusal{
			Code: r.Code, Status: r.Status, Message: r.Message, Details: r.Details,
		})
	}
	if env != nil && env.IdentityNotMapped != nil && (env.IdentityNotMapped.Account != "" || env.IdentityNotMapped.CloudRun != "") {
		r := env.IdentityNotMapped
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &identityNotMappedPrecheck{
			Account: r.Account, Profile: r.Profile, Broker: r.Broker, Namespace: r.Namespace,
			CloudRun: r.CloudRun, Agent: r.Agent, Mode: r.Mode,
		})
	}
	if d.Op == brokerDispatchOpMessage && env != nil && env.AgentIdleSuspending != nil {
		r := env.AgentIdleSuspending
		var ag *store.Agent
		if r.AgentID != "" || r.AgentSlug != "" || r.Phase != "" || r.SuspendReason != "" {
			ag = &store.Agent{
				ID:            r.AgentID,
				Slug:          r.AgentSlug,
				Phase:         r.Phase,
				SuspendReason: r.SuspendReason,
			}
		}
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &errAgentIdleSuspending{
			agent:         ag,
			claimActive:   r.ClaimActive,
			suspendReason: state.SuspendReason(r.SuspendReason),
		})
	}
	if d.Op == brokerDispatchOpMessage && env != nil && env.DeliveryMarkFailed != "" {
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &errDeliveryMarkFailed{err: errors.New(env.DeliveryMarkFailed)})
	}
	if d.Op == brokerDispatchOpMessage && env != nil && env.AgentNotMessageable != nil {
		var ag *store.Agent
		if ref := env.AgentNotMessageable; ref.AgentID != "" || ref.AgentSlug != "" || ref.DockerCheck {
			ag = &store.Agent{ID: ref.AgentID, Slug: ref.AgentSlug}
			if ref.DockerCheck {
				ag.AppliedConfig = &store.AgentAppliedConfig{DockerCheck: true}
			}
		}
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &errAgentNotMessageable{agent: ag})
	}
	if se := brokerErrorFromEnvelope(env); se != nil {
		return fmt.Errorf("dispatch %s failed: %w", d.Op, se)
	}
	if env != nil && hasEnvNeeds(env.EnvStillMissing) {
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &ErrEnvStillMissing{Requirements: env.EnvStillMissing})
	}
	sentinels := hubSentinelsFromEnvelopeForOp(d.Op, env)
	if env != nil && env.AgentDeleted {
		sentinels = append(sentinels, errQueuedStartAgentDeleted)
	}
	if len(sentinels) > 0 {
		return fmt.Errorf("dispatch %s failed: %w", d.Op, &dispatchHubError{msg: d.Error, sentinels: sentinels})
	}
	return fmt.Errorf("dispatch %s failed: %s", d.Op, d.Error)
}

// decodeDispatchFailure decodes a failed row's result, or returns nil when it
// is empty or not an envelope.
func decodeDispatchFailure(result string) *dispatchFailureEnvelope {
	if result == "" {
		return nil
	}
	var env dispatchFailureEnvelope
	if err := json.Unmarshal([]byte(result), &env); err != nil {
		return nil
	}
	return &env
}

// brokerErrorFromResult decodes a failed row's result into the broker's
// error, or returns nil when the result has no valid broker error.
func brokerErrorFromResult(result string) *brokerStatusError {
	return brokerErrorFromEnvelope(decodeDispatchFailure(result))
}

// brokerErrorFromEnvelope rebuilds the broker's error from status, body and
// retryAfter, or returns nil when there is none or its status is outside
// 400-599.
func brokerErrorFromEnvelope(env *dispatchFailureEnvelope) *brokerStatusError {
	if env == nil || env.BrokerError == nil {
		return nil
	}
	be := env.BrokerError
	if !isHTTPErrorStatus(be.Status) {
		return nil
	}
	return &brokerStatusError{StatusCode: be.Status, Body: be.Body, RetryAfter: be.RetryAfter}
}

// hubSentinelsFromEnvelope returns the known hub sentinel errors named by
// the envelope, ignoring unknown names.
func hubSentinelsFromEnvelope(env *dispatchFailureEnvelope) []error {
	return hubSentinelsFromEnvelopeForOp("", env)
}

func hubSentinelsFromEnvelopeForOp(op string, env *dispatchFailureEnvelope) []error {
	if env == nil {
		return nil
	}
	var out []error
	for _, name := range env.HubErrors {
		for _, hs := range dispatchHubSentinels {
			if hs.name == name {
				out = append(out, hs.err)
			}
		}
		if op == brokerDispatchOpMessage {
			for _, hs := range messageDispatchHubSentinels {
				if hs.name == name {
					out = append(out, hs.err)
				}
			}
		}
	}
	return out
}

// hasEnvNeeds reports whether reqs names at least one still-missing key; a
// still-missing answer without one is not carried.
func hasEnvNeeds(reqs *RemoteEnvRequirementsResponse) bool {
	return reqs != nil && len(reqs.Needs) > 0
}

func isHTTPErrorStatus(code int) bool { return code >= 400 && code <= 599 }

// cutBrokerErrorBody returns body cut to maxBrokerErrorBodyBytes. The cut
// backs off to the start of a UTF-8 sequence by at most utf8.UTFMax-1 bytes,
// so a multi-byte character is never split.
func cutBrokerErrorBody(body string) string {
	if len(body) <= maxBrokerErrorBodyBytes {
		return body
	}
	n := maxBrokerErrorBodyBytes
	for n > maxBrokerErrorBodyBytes-(utf8.UTFMax-1) && !utf8.RuneStart(body[n]) {
		n--
	}
	return body[:n]
}
