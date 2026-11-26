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
	"errors"
	"fmt"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// SuspendModeNative is the suspendMode a broker reports when the agent's
// runtime checkpointed the entry itself (the optional scionrt.Suspender
// capability). A suspend answered by the stop path carries no suspendMode,
// which the hub reads as "stop".
const SuspendModeNative = "native"

// suspendAgent answers POST /api/v1/agents/{id}/suspend.
//
// When the runtime holding the agent's entry suspends natively
// (scionrt.AsSuspender), the entry is resolved exactly as stopAgent
// resolves it (launch cancels, project scoping, the runId query, the
// record-less probe and the same error envelopes) and checkpointed with
// Suspend instead of stopped; the answer is 200 {"suspendMode":"native"}.
// Otherwise the suspend is a stop: a broker with no native suspender calls
// stopAgent itself, so its response is byte-identical to POST /stop.
func (s *Server) suspendAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	if !s.hasNativeSuspender() {
		s.stopAgent(w, r, id, projectID)
		return
	}

	ctx, span := tracer.Start(r.Context(), "broker.agent.suspend")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.project.id", projectID),
	)

	res, done := s.resolveStopLikeTarget(ctx, w, span, id, projectID, r.URL.Query().Get("runId"), r.URL.Query().Get(api.AgentIDQueryParam))
	if done {
		return
	}
	ref := resolvedStopRef(res.target, res.match, res.runID)
	rt := res.match.runtime
	if rt == nil {
		rt = managerRuntimeOf(res.mgr)
	}
	if rt == nil {
		_, rt = s.resolveAgentRuntimeTarget(ctx, id, projectID)
	}
	sus, ok := scionrt.AsSuspender(rt)
	if !ok {
		// The entry lives on a runtime without native suspend (another
		// runtime of a mixed broker): stop it, as stopAgent would.
		s.finishResolvedStop(ctx, w, span, id, projectID, res, ref)
		return
	}
	if err := sus.Suspend(ctx, ref); err != nil {
		if errors.Is(err, scionrt.ErrRunMismatch) || errors.Is(err, scionrt.ErrSuspendTargetGone) {
			// Same outcomes as a stop that met them: the resolved
			// entry was replaced or is gone, so nothing is left to
			// suspend. finishStopError answers them exactly as
			// stopAgent does (the stop envelope, no suspendMode).
			s.finishStopError(w, span, id, projectID, res, ref, err)
			return
		}
		span.SetStatus(codes.Error, err.Error())
		s.writeRuntimeOpError(w, ctx, "suspend agent", err, "agent_id", id)
		return
	}
	s.agentLifecycleLog.Info("Agent suspended",
		"agent_id", id, "project_id", projectID, "run_id", ref.RunID,
		"phase", string(state.PhaseSuspended), "suspend_mode", SuspendModeNative)
	s.forceHeartbeatAll("suspend", id)
	writeJSON(w, http.StatusOK, map[string]string{"suspendMode": SuspendModeNative})
}

// stopResolution is the runtime entry a stop-like operation (suspend)
// resolved, with what finishing it as a stop needs.
type stopResolution struct {
	target string
	mgr    agent.Manager
	match  agentMatch
	runID  string
	// cancelledOwn counts the launches and tracked starts of the
	// requested run (or unlabelled ones) that the resolution cancelled;
	// always 0 without a run ID.
	cancelledOwn int
}

// resolveStopLikeTarget resolves the entry a suspend acts on exactly as
// stopAgent resolves the entry it stops, with the same side effects
// (pending-resume drop, launch and in-flight start cancels) and the same
// responses for every outcome that ends before the runtime is called: done is
// true when a response has been written. It mirrors stopAgent's resolution
// step by step; keep the two in sync.
func (s *Server) resolveStopLikeTarget(ctx context.Context, w http.ResponseWriter, span trace.Span, id, projectID, runID, hubAgentID string) (stopResolution, bool) {
	span.SetAttributes(attribute.String("scion.agent.run_id", runID))
	s.pendingResume.dropIfRun(pendingResumeKey(id, projectID), runID)
	key := launchKey{ProjectID: projectID, Slug: id}
	res := stopResolution{runID: runID}

	var lookupErr error
	if runID == "" {
		woken := s.cancelLocalLaunchRecord(key, hubAgentID, "")
		if testHookStopBetweenCancels != nil {
			testHookStopBetweenCancels(key)
		}
		s.cancelInFlightStart(ctx, key)
		s.recancelLocalLaunch(key, hubAgentID, "", woken)
		res.match, lookupErr = s.lookupAgentMatch(ctx, id, projectID)
		if own := s.ownRuntimeFor(ctx); own != nil && errors.Is(lookupErr, ErrAgentNotFound) {
			m, err := s.previousRuntimeMatch(ctx, own, id, projectID, res.match, lookupErr,
				"Agent suspend: runtime list failed while searching the other runtimes; skipped")
			var ambiguous *previousRuntimeAmbiguousError
			switch {
			case errors.As(err, &ambiguous):
				span.SetStatus(codes.Error, err.Error())
				s.agentLifecycleLog.Warn("Agent suspend refused: more than one container of the agent found in other runtimes",
					"agent_id", id, "project_id", projectID, "containers", ambiguous.containers)
				writeError(w, http.StatusConflict, ErrCodeConflict, fmt.Sprintf(
					"agent '%s' was not stopped: %d containers of it were found in other runtimes", id, ambiguous.containers), nil)
				return res, true
			case err == nil && m.containerID != "":
				res.match, lookupErr = m, nil
			}
		}
	} else {
		res.match, lookupErr = s.lookupAgentMatchForRun(ctx, id, projectID, runID)
		if s.refuseStopRunMismatch(w, span, key, id, runID, res.match, lookupErr, stopCheckWithInFlight) {
			return res, true
		}
		woken := s.cancelLocalLaunchRecord(key, hubAgentID, runID)
		if testHookStopBetweenCancels != nil {
			testHookStopBetweenCancels(key)
		}
		res.cancelledOwn = s.cancelInFlightStartRun(ctx, key, runID)
		wokeLaunch := woken != nil
		if s.recancelLocalLaunch(key, hubAgentID, runID, woken) {
			wokeLaunch = true
		}
		if wokeLaunch {
			res.cancelledOwn++
		}
		res.match, lookupErr = s.lookupAgentMatchForRun(ctx, id, projectID, runID)
		if current, mismatch := s.stopRunMismatch(key, runID, res.match, lookupErr, stopCheckEntryOnly); mismatch {
			if res.cancelledOwn > 0 {
				s.agentLifecycleLog.Warn("Agent suspend: cancelled the requested run's start; another run holds the name and is left untouched",
					"agent_id", id, "project_id", projectID, "run_id", runID, "current_run_id", current)
				s.writeStopAccepted(w, id)
				return res, true
			}
			s.refuseStopRunMismatch(w, span, key, id, runID, res.match, lookupErr, stopCheckEntryOnly)
			return res, true
		}
	}

	var err error
	if runID == "" || res.match.containerID != "" || (lookupErr != nil && !errors.Is(lookupErr, ErrAgentNotFound)) {
		res.target, res.mgr, err = s.projectScopedTargetFrom(ctx, id, projectID, res.match, lookupErr)
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		if errors.Is(err, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, err, id, "stop", "")
			return res, true
		}
		s.writeRuntimeOpError(w, ctx, "stop agent", err, "agent_id", id)
		return res, true
	}
	if res.target == "" {
		if projectID != "" && s.hasRecordlessProber() {
			scope, recordless, perr := recordlessActorProbe(ctx, s.allManagers(ctx), projectID)
			if perr != nil {
				span.SetStatus(codes.Error, perr.Error())
				s.agentLifecycleLog.Warn("Agent suspend: record-less actor probe failed", "agent_id", id, "project_id", projectID, "error", perr)
				RuntimeError(w, "Failed to stop agent")
				return res, true
			}
			if len(recordless) > 0 {
				bodyMsg := fmt.Sprintf("%d actor(s) with no runtime-process record after a runtime restart; agent identity unknown; operator cleanup required", len(recordless))
				s.agentLifecycleLog.Warn("Agent suspend: agent identity unknown after a runtime process restart",
					"agent_id", id, "project_id", projectID, logKeyRuntimeScope, scope, "recordless_actors", recordless, "error", bodyMsg)
				AgentIdentityUnknown(w, bodyMsg)
				return res, true
			}
		}
		s.agentLifecycleLog.Info("Agent suspended (not found in project)",
			"agent_id", id,
			"phase", string(state.PhaseStopped))
		s.writeStopAccepted(w, id)
		return res, true
	}
	return res, false
}

// finishResolvedStop stops a resolved entry and answers as stopAgent does
// after its own resolution.
func (s *Server) finishResolvedStop(ctx context.Context, w http.ResponseWriter, span trace.Span, id, projectID string, res stopResolution, ref scionrt.RunRef) {
	if err := res.mgr.StopTarget(ctx, ref); err != nil {
		if errors.Is(err, scionrt.ErrRunMismatch) || isContainerStopTolerable(err) {
			s.finishStopError(w, span, id, projectID, res, ref, err)
			return
		}
		s.writeRuntimeOpError(w, ctx, "stop agent", err, "agent_id", id)
		return
	}
	s.agentLifecycleLog.Info("Agent stopped",
		"agent_id", id,
		"phase", string(state.PhaseStopped))
	s.writeStopAccepted(w, id)
}

// finishStopError answers a stop (or a native suspend) of the resolved
// entry that failed with scionrt.ErrRunMismatch or a tolerable "already
// stopped / not found" error, exactly as stopAgent answers them.
func (s *Server) finishStopError(w http.ResponseWriter, span trace.Span, id, projectID string, res stopResolution, ref scionrt.RunRef, err error) {
	if errors.Is(err, scionrt.ErrRunMismatch) {
		switch {
		case res.runID != "" && res.cancelledOwn > 0:
			s.agentLifecycleLog.Warn("Agent suspend: cancelled the requested run's start; the runtime entry was replaced and is left untouched",
				"agent_id", id, "project_id", projectID, "run_id", res.runID,
				"resolved_run_id", ref.RunID, "error", err)
		case res.runID != "":
			span.SetStatus(codes.Error, "run mismatch")
			s.agentLifecycleLog.Info("Agent suspend: runtime entry now belongs to another run; leaving it untouched",
				"agent_id", id, "project_id", projectID, "run_id", res.runID,
				"resolved_run_id", ref.RunID, "error", err)
			RunMismatch(w, res.runID, "")
			return
		default:
			s.agentLifecycleLog.Info("Agent suspended (resolved entry replaced by another run)",
				"agent_id", id, "project_id", projectID,
				"resolved_run_id", ref.RunID, "error", err,
				"phase", string(state.PhaseStopped))
		}
		s.writeStopAccepted(w, id)
		return
	}
	s.agentLifecycleLog.Info("Agent stopped (already stopped/not found)",
		"agent_id", id,
		"phase", string(state.PhaseStopped))
	s.writeStopAccepted(w, id)
}

// managerRuntimeOf returns the runtime behind mgr, or nil when it cannot
// be identified (managerSupportsAsyncLaunch's rule).
func managerRuntimeOf(mgr agent.Manager) scionrt.Runtime {
	switch m := mgr.(type) {
	case *agent.AgentManager:
		return m.Runtime
	case managerRuntimeProvider:
		return m.managerRuntime()
	}
	return nil
}

// hasNativeSuspender reports whether the default runtime or any registered
// auxiliary runtime suspends natively (scionrt.AsSuspender). A broker with
// none answers every suspend through stopAgent itself.
func (s *Server) hasNativeSuspender() bool {
	if _, ok := scionrt.AsSuspender(s.currentRuntime()); ok {
		return true
	}
	if _, ok := scionrt.AsSuspender(managerRuntimeOf(s.currentManager())); ok {
		return true
	}
	s.auxiliaryRuntimesMu.RLock()
	defer s.auxiliaryRuntimesMu.RUnlock()
	for _, aux := range s.auxiliaryRuntimes {
		if _, ok := scionrt.AsSuspender(aux.Runtime); ok {
			return true
		}
		if aux.Manager != nil {
			if _, ok := scionrt.AsSuspender(managerRuntimeOf(aux.Manager)); ok {
				return true
			}
		}
	}
	return false
}
