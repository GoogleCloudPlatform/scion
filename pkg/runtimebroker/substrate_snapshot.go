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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const maxSnapshotTagBodyBytes = 64 * 1024

// SnapshotTagRequest is the JSON body for POST /api/v1/agents/{id}/snapshot-tag.
type SnapshotTagRequest struct {
	Name      string `json:"name"`
	Published bool   `json:"published,omitempty"`
}

// SnapshotTagResponse is the JSON body returned by POST /api/v1/agents/{id}/snapshot-tag.
type SnapshotTagResponse struct {
	Atespace  string `json:"atespace"`
	Name      string `json:"name"`
	Published bool   `json:"published"`
	Template  string `json:"template,omitempty"`
	State     string `json:"state,omitempty"`
}

// RevertAgentResponse is the JSON body returned by POST /api/v1/agents/{id}/revert.
type RevertAgentResponse struct {
	Reverted bool `json:"reverted"`
}

// resolveSnapshotTarget resolves an existing agent entry for snapshot-tag or
// revert. Unlike resolveStopLikeTarget, a missing agent returns 404 NotFound
// (never 202 Accepted) and in-flight launches are not cancelled.
func (s *Server) resolveSnapshotTarget(ctx context.Context, w http.ResponseWriter, span trace.Span, id, projectID, runID, opName string) (scionrt.RunRef, scionrt.Runtime, bool) {
	if s.refuseIfDraining(w, opName, id) {
		return scionrt.RunRef{}, nil, false
	}
	span.SetAttributes(attribute.String("scion.agent.run_id", runID))

	var (
		match     agentMatch
		lookupErr error
	)
	if runID == "" {
		match, lookupErr = s.lookupAgentMatch(ctx, id, projectID)
		if own := s.ownRuntimeFor(ctx); own != nil && errors.Is(lookupErr, ErrAgentNotFound) {
			m, err := s.previousRuntimeMatch(ctx, own, id, projectID, match, lookupErr,
				fmt.Sprintf("Agent %s: runtime list failed while searching the other runtimes; skipped", opName))
			var ambiguous *previousRuntimeAmbiguousError
			switch {
			case errors.As(err, &ambiguous):
				span.SetStatus(codes.Error, err.Error())
				writeError(w, http.StatusConflict, ErrCodeConflict, fmt.Sprintf(
					"agent '%s' cannot be targeted for %s: %d containers of it were found in other runtimes", id, opName, ambiguous.containers), nil)
				return scionrt.RunRef{}, nil, false
			case err == nil && m.containerID != "":
				match, lookupErr = m, nil
			}
		}
	} else {
		key := launchKey{ProjectID: projectID, Slug: id}
		match, lookupErr = s.lookupAgentMatchForRun(ctx, id, projectID, runID)
		if s.refuseStopRunMismatch(w, span, key, id, runID, match, lookupErr, stopCheckEntryOnly) {
			return scionrt.RunRef{}, nil, false
		}
	}

	var (
		target string
		mgr    = s.currentManager()
		err    error
	)
	if runID == "" || match.containerID != "" || (lookupErr != nil && !errors.Is(lookupErr, ErrAgentNotFound)) {
		target, mgr, err = s.projectScopedTargetFrom(ctx, id, projectID, match, lookupErr)
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		if errors.Is(err, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, err, id, opName, "")
			return scionrt.RunRef{}, nil, false
		}
		s.writeRuntimeOpError(w, ctx, opName+" agent", err, "agent_id", id)
		return scionrt.RunRef{}, nil, false
	}
	if target == "" {
		if projectID != "" && s.hasRecordlessProber() {
			scope, recordless, perr := recordlessActorProbe(ctx, s.allManagers(ctx), projectID)
			if perr != nil {
				span.SetStatus(codes.Error, perr.Error())
				s.agentLifecycleLog.Warn(fmt.Sprintf("Agent %s: record-less actor probe failed", opName), "agent_id", id, "project_id", projectID, "error", perr)
				RuntimeError(w, fmt.Sprintf("Failed to %s agent", opName))
				return scionrt.RunRef{}, nil, false
			}
			if len(recordless) > 0 {
				bodyMsg := fmt.Sprintf("%d actor(s) with no runtime-process record after a runtime restart; agent identity unknown; operator cleanup required", len(recordless))
				s.agentLifecycleLog.Warn(fmt.Sprintf("Agent %s: agent identity unknown after a runtime process restart", opName),
					"agent_id", id, "project_id", projectID, logKeyRuntimeScope, scope, "recordless_actors", recordless, "error", bodyMsg)
				AgentIdentityUnknown(w, bodyMsg)
				return scionrt.RunRef{}, nil, false
			}
		}
		NotFound(w, "Agent")
		return scionrt.RunRef{}, nil, false
	}

	ref := resolvedStopRef(target, match, runID)
	rt := match.runtime
	if rt == nil {
		rt = managerRuntimeOf(mgr)
	}
	if rt == nil {
		_, rt = s.resolveAgentRuntimeTarget(ctx, id, projectID)
	}
	return ref, rt, true
}

// snapshotTagAgent answers POST /api/v1/agents/{id}/snapshot-tag.
func (s *Server) snapshotTagAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx, span := tracer.Start(r.Context(), "broker.agent.snapshot_tag")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.project.id", projectID),
	)

	var req SnapshotTagRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSnapshotTagBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			ValidationError(w, "snapshot-tag request body is required", nil)
			return
		}
		BadRequest(w, fmt.Sprintf("invalid snapshot-tag request body: %v", err))
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		BadRequest(w, "invalid snapshot-tag request body: trailing data")
		return
	}
	if err := api.ValidateSubstrateTagName(req.Name); err != nil {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "name"})
		return
	}

	runID := r.URL.Query().Get("runId")
	ref, rt, ok := s.resolveSnapshotTarget(ctx, w, span, id, projectID, runID, "snapshot-tag")
	if !ok {
		return
	}

	tagger, supported := scionrt.AsSnapshotTagger(rt)
	if !supported {
		writeError(w, http.StatusNotImplemented, ErrCodeSnapshotNotImplemented,
			"agent runtime does not support snapshot tagging", nil)
		return
	}
	s.pendingResume.dropIfRun(pendingResumeKey(id, projectID), runID)

	info, err := tagger.CreateTag(ctx, ref, scionrt.CreateSnapshotTagOptions{
		Name:      req.Name,
		Published: req.Published,
	})
	if err != nil {
		switch {
		case errors.Is(err, scionrt.ErrRunMismatch):
			span.SetStatus(codes.Error, "run mismatch")
			RunMismatch(w, runID, "")
			return
		case errors.Is(err, scionrt.ErrSnapshotTargetGone):
			NotFound(w, "Agent")
			return
		case errors.Is(err, scionrt.ErrTagAlreadyExists):
			span.SetStatus(codes.Error, err.Error())
			s.agentLifecycleLog.Warn("Agent snapshot-tag conflict",
				"agent_id", id, "project_id", projectID, "tag_name", req.Name, "error", err)
			writeError(w, http.StatusConflict, ErrCodeConflict,
				fmt.Sprintf("snapshot tag %q already exists", req.Name), nil)
			return
		default:
			span.SetStatus(codes.Error, err.Error())
			s.writeRuntimeOpError(w, ctx, "snapshot-tag agent", err, "agent_id", id)
			return
		}
	}

	s.agentLifecycleLog.Info("Agent snapshot-tagged",
		"agent_id", id, "project_id", projectID, "run_id", ref.RunID,
		"phase", string(state.PhaseSuspended), "tag_atespace", info.Atespace, "tag_name", info.Name, "published", info.Published)
	s.forceHeartbeatAll("snapshot-tag", id)
	writeJSON(w, http.StatusOK, SnapshotTagResponse{
		Atespace:  info.Atespace,
		Name:      info.Name,
		Published: info.Published,
		Template:  info.Template,
		State:     info.State,
	})
}

// revertAgent answers POST /api/v1/agents/{id}/revert.
func (s *Server) revertAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx, span := tracer.Start(r.Context(), "broker.agent.revert")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.project.id", projectID),
	)

	runID := r.URL.Query().Get("runId")
	ref, rt, ok := s.resolveSnapshotTarget(ctx, w, span, id, projectID, runID, "revert")
	if !ok {
		return
	}

	reverter, supported := scionrt.AsReverter(rt)
	if !supported {
		writeError(w, http.StatusNotImplemented, ErrCodeSnapshotNotImplemented,
			"agent runtime does not support in-place revert", nil)
		return
	}
	s.pendingResume.dropIfRun(pendingResumeKey(id, projectID), runID)

	if err := reverter.Revert(ctx, ref); err != nil {
		switch {
		case errors.Is(err, scionrt.ErrRunMismatch):
			span.SetStatus(codes.Error, "run mismatch")
			RunMismatch(w, runID, "")
			return
		case errors.Is(err, scionrt.ErrSnapshotTargetGone):
			NotFound(w, "Agent")
			return
		case errors.Is(err, scionrt.ErrRevertPrecondition):
			span.SetStatus(codes.Error, err.Error())
			s.agentLifecycleLog.Warn("Agent revert precondition failed",
				"agent_id", id, "project_id", projectID, "error", err)
			writeError(w, http.StatusConflict, ErrCodeConflict,
				scionrt.ErrRevertPrecondition.Error(), nil)
			return
		default:
			span.SetStatus(codes.Error, err.Error())
			s.writeRuntimeOpError(w, ctx, "revert agent", err, "agent_id", id)
			return
		}
	}

	s.agentLifecycleLog.Info("Agent reverted",
		"agent_id", id, "project_id", projectID, "run_id", ref.RunID,
		"phase", string(state.PhaseSuspended))
	s.forceHeartbeatAll("revert", id)
	writeJSON(w, http.StatusOK, RevertAgentResponse{Reverted: true})
}
