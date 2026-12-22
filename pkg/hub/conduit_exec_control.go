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
	"net/http"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Typed client of the exec control routes (exec-schedules design
// "sciontool exec control routes", D9 = b';
// .design/conduit/exec-control-routes.md). Only the scheduler's exec event
// handler and its run tracker and sweeper may call these (ptone/scion#7883):
// never a user-facing endpoint, and there is no API through which a caller
// reaches exec-start. TestExecControlCallers guards that.
//
// Both calls go through callAgentControlPinned: the agent's own conduit
// session of the run's launch only, only when the session advertises the
// route, with agentcontrol.HubExecCallTimeout. The hub never resends
// exec-start: one attempt per run; on an ambiguous error the caller only
// polls exec-status.

// execRunOwner identifies which hub subsystem is starting an exec run and
// therefore which experiment gate and target-kind policy applies (design §4.8).
type execRunOwner string

const (
	// execOwnerScheduled is the scheduled-exec / trigger-exec fire pipeline.
	// Requires hub.exec_schedules + hub.conduit + conduitRoutable().
	execOwnerScheduled execRunOwner = "scheduled"
	// execOwnerCommandRun is the human-approved command-run executor.
	// Requires hub.command_requests + hub.conduit + conduitRoutable() and
	// refuses any target that is not a shell execution container (AC-S2).
	execOwnerCommandRun execRunOwner = "command_run"
	// execOwnerArtifactApp is the interactive artifact app deterministic
	// action handler executor (ptone/scion#12474).
	// Requires hub.artifacts_apps + hub.conduit + conduitRoutable() and
	// refuses any target that is a shell execution container.
	execOwnerArtifactApp execRunOwner = "artifact_app"
)

// execTargetPolicy defines the container-kind constraint enforced by
// callAgentExec before any Conduit RPC is sent.
type execTargetPolicy int

const (
	execTargetAny execTargetPolicy = iota
	execTargetShellOnly
	execTargetNonShellOnly
)

// ErrExecSchedulesDisabled: exec-start was not sent because the hub gate
// is closed (hub.exec_schedules or hub.conduit off, or conduit not served;
// AC18). Only new starts are gated: exec-status recovery of admitted runs
// is not.
var ErrExecSchedulesDisabled = errors.New("agent exec: exec schedules are disabled on this hub")

// ErrCommandRequestsDisabled: exec-start for an approved command run was not
// sent because hub.command_requests or hub.conduit is off, or conduit is not
// routable.
var ErrCommandRequestsDisabled = errors.New("agent exec: command requests are disabled on this hub")

// ErrCommandRunTargetNotShell: exec-start for an approved command run was
// refused because the target agent is not a shell execution container (AC-S2).
var ErrCommandRunTargetNotShell = errors.New("agent exec: command run target is not an execution container")

// ErrArtifactAppsDisabled: exec-start for an interactive artifact app handler
// was not sent because hub.artifacts_apps or hub.conduit is off, or conduit is
// not routable.
var ErrArtifactAppsDisabled = errors.New("agent exec: interactive artifact apps are disabled on this hub")

// ErrArtifactAppTargetIsShell: exec-start for an interactive artifact app
// handler was refused because the target agent is a shell execution container.
var ErrArtifactAppTargetIsShell = errors.New("agent exec: interactive artifact app target is a shell execution container")

// ErrAgentExecWorkdirUnsupported: exec-start carried a non-empty workdir, but
// the target agent's Conduit session did not advertise agentcontrol.FeatureExecWorkdir.
// Nothing was sent.
var ErrAgentExecWorkdirUnsupported = errors.New("agent exec: sciontool lacks exec_workdir.v1")

// ErrAgentExecLaunchChanged: the agent's current launch, or the only
// session the router can resolve, is not of the launch the run was admitted
// under (D9-S3). Nothing was sent; the run is abandoned, never queried on a
// replacement incarnation.
var ErrAgentExecLaunchChanged = errors.New("agent exec: the agent's launch changed")

// errExecCaptureUnsupported: the run requested output capture, but the pinned
// agent session's Hello.capabilities.features does not advertise
// exec_capture.v1. Nothing was sent; the fire is recorded as failed
// (capture_unsupported).
var errExecCaptureUnsupported = errors.New("agent exec: target session does not advertise exec_capture.v1")

// ErrAgentExecContextUnsupported: exec-start carried trigger_context, but the
// target agent's Conduit session did not advertise agentcontrol.FeatureExecContextV1.
// Nothing was sent; trigger-routed exec runs fail closed rather than starting
// without SCION_TRIGGER_CONTEXT.
var ErrAgentExecContextUnsupported = errors.New("agent exec: sciontool lacks exec_context.v1")

// AgentExecLaunchChangedError wraps ErrAgentExecLaunchChanged.
type AgentExecLaunchChangedError struct {
	AgentID string
}

func (e *AgentExecLaunchChangedError) Error() string {
	return fmt.Sprintf("%v: agent %s (nothing sent)", ErrAgentExecLaunchChanged, e.AgentID)
}

func (e *AgentExecLaunchChangedError) Unwrap() error { return ErrAgentExecLaunchChanged }

// StartAgentExecRun sends exec-start for one admitted run to the agent's
// launch launchID. It sets req.V and, when the caller left it zero,
// req.NotAfterUnixMS (send time plus agentcontrol.ExecNotAfter, on the hub
// clock). The scheduler passes the deadline it froze at admission, which is
// never refreshed for a delayed send (ptone/scion#7883 P3-R1). req is
// validated before sending; an invalid req is an
// *agentcontrol.ExecFieldError and nothing is sent.
//
// It is the hub gate of AC18: nothing is sent unless hub.exec_schedules and
// hub.conduit are both on and conduit is served (ErrExecSchedulesDisabled).
//
// A nil error carries the agent's documented answer (ExecResult.Status
// 202, 200 replayed, 409 overlap/busy/mismatch, 408 expired_before_start,
// 400). Errors:
//   - ErrExecSchedulesDisabled: the hub gate is closed; nothing was sent;
//   - router.ErrNoSession (possibly wrapped) or ErrAgentControlNotAdvertised
//     (wrapped): nothing was sent (the run is skipped, "agent executor
//     unavailable");
//   - *AgentExecLaunchChangedError: the agent's launch, or the resolvable
//     session's, is not launchID; nothing was sent;
//   - agentcontrol.ErrExecSchema (wrapped): the agent answered something
//     outside the schema; never success;
//   - otherwise the store, router or session error. A timeout or drop after
//     send is ambiguous: the run may have started.
func (s *Server) StartAgentExecRun(ctx context.Context, owner execRunOwner, agentID, launchID string, req agentcontrol.ExecStartRequest) (agentcontrol.ExecResult, error) {
	var targetPolicy execTargetPolicy
	switch owner {
	case execOwnerScheduled:
		if !s.execSchedulesEnabled() || !s.conduitRoutable() {
			return agentcontrol.ExecResult{}, ErrExecSchedulesDisabled
		}
		targetPolicy = execTargetAny
	case execOwnerCommandRun:
		if !s.experimentEnabled(experiments.CommandRequests) || !s.experimentEnabled(conduitExperiment) || !s.conduitRoutable() {
			return agentcontrol.ExecResult{}, ErrCommandRequestsDisabled
		}
		targetPolicy = execTargetShellOnly
	case execOwnerArtifactApp:
		if !s.experimentEnabled(experiments.ArtifactsApps) || !s.experimentEnabled(conduitExperiment) || !s.conduitRoutable() {
			return agentcontrol.ExecResult{}, ErrArtifactAppsDisabled
		}
		targetPolicy = execTargetNonShellOnly
	default:
		return agentcontrol.ExecResult{}, fmt.Errorf("agent exec: unknown exec run owner %q", owner)
	}
	req.V = agentcontrol.ExecVersion
	if req.NotAfterUnixMS <= 0 {
		req.NotAfterUnixMS = time.Now().Add(agentcontrol.ExecNotAfter).UnixMilli()
	}
	if err := req.Validate(); err != nil {
		return agentcontrol.ExecResult{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return agentcontrol.ExecResult{}, err
	}
	var requireFeatures []string
	if req.Capture != "" {
		requireFeatures = append(requireFeatures, agentcontrol.FeatureExecCapture)
	}
	if req.TriggerContext != "" {
		requireFeatures = append(requireFeatures, agentcontrol.FeatureExecContextV1)
	}
	if req.Workdir != "" {
		requireFeatures = append(requireFeatures, agentcontrol.FeatureExecWorkdir)
	}
	status, resp, err := s.callAgentExec(ctx, agentID, launchID, targetPolicy, agentcontrol.RouteExecStart, body, requireFeatures...)
	if err != nil {
		return agentcontrol.ExecResult{}, err
	}
	return agentcontrol.ParseExecStartAnswer(status, resp)
}

// AgentExecRunStatus reads exec-status for runID on the agent's launch
// launchID. It is a read and safe to repeat. A nil error carries 200
// running or finished, or 404 unknown (ExecResult.State). Errors are as for
// StartAgentExecRun, except that it is not gated on the hub's experiment
// flags (AC18): turning hub.exec_schedules or hub.conduit off stops new
// starts but never the outcome recovery of runs already admitted. It needs
// only a conduit router. A 400 is a schema error (the hub sent a bad
// request). captureMode is the capture mode requested for the run ("" for
// non-capture runs).
func (s *Server) AgentExecRunStatus(ctx context.Context, agentID, launchID, runID, captureMode string) (agentcontrol.ExecResult, error) {
	req := agentcontrol.ExecStatusRequest{V: agentcontrol.ExecVersion, RunID: runID}
	if err := req.Validate(); err != nil {
		return agentcontrol.ExecResult{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return agentcontrol.ExecResult{}, err
	}
	status, resp, err := s.callAgentExec(ctx, agentID, launchID, execTargetAny, agentcontrol.RouteExecStatus, body)
	if err != nil {
		return agentcontrol.ExecResult{}, err
	}
	return agentcontrol.ParseExecStatusAnswer(status, resp, captureMode)
}

// callAgentExec calls an exec route on the agent's launch launchID only
// (D9-S3). It reads the agent row once, refuses a row whose launch is not
// launchID (nothing sent), and routes with that validated snapshot's
// incarnation facts (callAgentControlPinned), so the call can reach only a
// session of launch launchID, locally or through another relay, never a
// replacement incarnation.
func (s *Server) callAgentExec(ctx context.Context, agentID, launchID string, targetPolicy execTargetPolicy, route string, body []byte, requireFeatures ...string) (int, []byte, error) {
	if launchID == "" {
		return 0, nil, &AgentExecLaunchChangedError{AgentID: agentID}
	}
	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return 0, nil, err
	}
	if agent == nil {
		// The store contract returns ErrNotFound rather than a nil row;
		// a store (or wrapper) that breaks it is treated the same way, and
		// nothing is sent.
		return 0, nil, store.ErrNotFound
	}
	switch targetPolicy {
	case execTargetShellOnly:
		if !isShellAgent(agent) {
			return 0, nil, ErrCommandRunTargetNotShell
		}
	case execTargetNonShellOnly:
		if isShellAgent(agent) {
			return 0, nil, ErrArtifactAppTargetIsShell
		}
	}
	if agent.RunID != launchID {
		return 0, nil, &AgentExecLaunchChangedError{AgentID: agentID}
	}
	return s.callAgentControlPinned(ctx, agent, route, body, execSeamDuration(&scheduledExecCallTimeout), requireFeatures...)
}

// callAgentControlPinned is callAgentControlJSON for an agent snapshot the
// caller has already validated: the router is asked for the snapshot's
// incarnation (agentIncarnationFacts of agent, not a fresh read of the
// row), and the resolved session must have been admitted with the
// snapshot's launch id. A session admitted through the interim generation
// fallback, or of any other launch, is refused before anything is sent
// (*AgentExecLaunchChangedError). A session's incarnation is fixed at
// admission and a relayed call is delivered to the resolved session id, so
// this holds locally and across nodes. The route (and optional requireFeature)
// must be advertised before anything is sent.
//
// Unlike callAgentControlJSON it does not check the hub's conduit
// experiment flag, only that a router exists: the caller owns the gate
// (StartAgentExecRun gates new starts; AgentExecRunStatus recovers admitted
// runs whatever the flags, AC18).
func (s *Server) callAgentControlPinned(ctx context.Context, agent *store.Agent, route string, body []byte, timeout time.Duration, requireFeatures ...string) (int, []byte, error) {
	rtr := s.conduitRouter()
	if rtr == nil {
		return 0, nil, router.ErrNoSession
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req := router.Request{
		Op:    router.OpStatefulRPC,
		Kind:  registry.PrincipalAgent,
		ID:    agent.ID,
		Want:  registry.Want{ProjectID: agent.ProjectID},
		Agent: agentIncarnationFacts(agent),
	}
	rpc := &conduitv1.RpcRequest{
		Method:  http.MethodPost,
		Path:    agentControlPrefix + route,
		Body:    body,
		Headers: map[string]string{"Content-Type": "application/json"},
	}
	var status int
	var respBody []byte
	err := rtr.Do(ctx, req, func(ctx context.Context, res router.Resolved) error {
		if res.Record.EndpointIncarnation != agent.RunID || res.Want.Incarnation != agent.RunID {
			return &AgentExecLaunchChangedError{AgentID: agent.ID}
		}
		if !slices.Contains(res.Session.Info().Capabilities.GetRpc(), route) {
			return fmt.Errorf("%w: agent %s, route %s", ErrAgentControlNotAdvertised, agent.ID, route)
		}
		for _, requireFeature := range requireFeatures {
			if requireFeature == "" || slices.Contains(res.Session.Info().Capabilities.GetFeatures(), requireFeature) {
				continue
			}
			switch requireFeature {
			case agentcontrol.FeatureExecContextV1:
				return fmt.Errorf("%w: agent %s", ErrAgentExecContextUnsupported, agent.ID)
			case agentcontrol.FeatureExecCapture:
				return fmt.Errorf("%w: agent %s, feature %s", errExecCaptureUnsupported, agent.ID, requireFeature)
			case agentcontrol.FeatureExecWorkdir:
				return fmt.Errorf("%w: agent %s", ErrAgentExecWorkdirUnsupported, agent.ID)
			default:
				return fmt.Errorf("%w: agent %s, feature %s", ErrAgentControlNotAdvertised, agent.ID, requireFeature)
			}
		}
		resp, err := res.Session.Call(ctx, rpc)
		if err != nil {
			return err
		}
		status, respBody = int(resp.GetStatus()), resp.GetBody()
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return status, respBody, nil
}
