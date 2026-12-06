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
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// AcknowledgeMountsRequest is the optional request body for
// POST /api/v1/agents/{id}/acknowledge-mounts.
type AcknowledgeMountsRequest struct {
	ActorID string `json:"actorId,omitempty"`
}

// AcknowledgeMountsResponse is the response of
// POST /api/v1/agents/{id}/acknowledge-mounts. It never includes host
// filesystem paths.
type AcknowledgeMountsResponse struct {
	Status         string    `json:"status"`
	Agent          string    `json:"agent"`
	ContainerID    string    `json:"containerId,omitempty"`
	MissingIndices []int     `json:"missingIndices,omitempty"`
	BindsDigest    string    `json:"bindsDigest,omitempty"`
	AcknowledgedBy string    `json:"acknowledgedBy,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledgedAt"`
}

// unverifiedMountEntry records a running container held unverified (or
// explicitly acknowledged by an operator) after a missing host bind source was
// detected on a pre-label container.
type unverifiedMountEntry struct {
	RuntimeName    string
	ContainerID    string
	Agent          api.AgentInfo
	MissingIndices []int
	BindsDigest    string
	MarkedAt       time.Time
	Acknowledged   bool
	AcknowledgedAt time.Time
	AckedBy        string
	AckBindsDigest string
	AckMissing     []int
}

func (e *unverifiedMountEntry) clone() *unverifiedMountEntry {
	if e == nil {
		return nil
	}
	cp := *e
	cp.MissingIndices = slices.Clone(e.MissingIndices)
	cp.AckMissing = slices.Clone(e.AckMissing)
	return &cp
}

// unverifiedMountRegistry tracks running containers held unverified because a
// host bind mount source returned fs.ErrNotExist. Acknowledgements are kept in
// memory only so a broker restart re-evaluates missing sources fresh.
type unverifiedMountRegistry struct {
	mu      sync.RWMutex
	entries map[string]*unverifiedMountEntry
}

func newUnverifiedMountRegistry() *unverifiedMountRegistry {
	return &unverifiedMountRegistry{
		entries: map[string]*unverifiedMountEntry{},
	}
}

// HasAny reports whether there is at least one active (unacknowledged) hold.
func (r *unverifiedMountRegistry) HasAny() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, e := range r.entries {
		if !e.Acknowledged {
			return true
		}
	}
	return false
}

// Hold marks a container held unverified for the observed (bindsDigest,
// missingIndices). If the container was already explicitly acknowledged for
// the exact same (bindsDigest, missingIndices), the acknowledgement remains
// active and Hold returns transitioned=false. If a new bind disappears or the
// bind set changes, any prior acknowledgement is invalidated and Hold returns
// transitioned=true.
func (r *unverifiedMountRegistry) Hold(runtimeName string, a api.AgentInfo, bindsDigest string, missingIndices []int) (transitioned bool) {
	if r == nil || runtimeName == "" || a.ContainerID == "" {
		return false
	}
	key := failureKey(runtimeName, a.ContainerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	existing, ok := r.entries[key]
	if ok && existing.Acknowledged &&
		existing.AckBindsDigest == bindsDigest &&
		slices.Equal(existing.AckMissing, missingIndices) {
		existing.Agent = a
		return false
	}
	changed := !ok || existing.Acknowledged ||
		existing.BindsDigest != bindsDigest ||
		!slices.Equal(existing.MissingIndices, missingIndices)
	markedAt := time.Now().UTC()
	if ok && !changed && !existing.MarkedAt.IsZero() {
		markedAt = existing.MarkedAt
	}
	r.entries[key] = &unverifiedMountEntry{
		RuntimeName:    runtimeName,
		ContainerID:    a.ContainerID,
		Agent:          a,
		MissingIndices: slices.Clone(missingIndices),
		BindsDigest:    bindsDigest,
		MarkedAt:       markedAt,
	}
	return changed
}

// Acknowledge records an explicit operator acknowledgement bound to the
// container's current (bindsDigest, missingIndices).
func (r *unverifiedMountRegistry) Acknowledge(runtimeName string, a api.AgentInfo, bindsDigest string, missingIndices []int, actorID string) time.Time {
	now := time.Now().UTC()
	if r == nil || runtimeName == "" || a.ContainerID == "" {
		return now
	}
	key := failureKey(runtimeName, a.ContainerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	markedAt := now
	if existing, ok := r.entries[key]; ok && !existing.MarkedAt.IsZero() {
		markedAt = existing.MarkedAt
	}
	r.entries[key] = &unverifiedMountEntry{
		RuntimeName:    runtimeName,
		ContainerID:    a.ContainerID,
		Agent:          a,
		MissingIndices: slices.Clone(missingIndices),
		BindsDigest:    bindsDigest,
		MarkedAt:       markedAt,
		Acknowledged:   true,
		AcknowledgedAt: now,
		AckedBy:        actorID,
		AckBindsDigest: bindsDigest,
		AckMissing:     slices.Clone(missingIndices),
	}
	return now
}

// HoldUnacknowledged ensures (runtimeName, a.ContainerID) is actively held
// unacknowledged, revoking any prior operator acknowledgement. Used on a
// confirmed ErrControlPathMount violation so the container stays blocked if
// rt.Stop fails.
func (r *unverifiedMountRegistry) HoldUnacknowledged(runtimeName string, a api.AgentInfo, bindsDigest string) {
	if r == nil || runtimeName == "" || a.ContainerID == "" {
		return
	}
	key := failureKey(runtimeName, a.ContainerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.entries[key]; ok {
		existing.Acknowledged = false
		existing.AcknowledgedAt = time.Time{}
		existing.AckedBy = ""
		existing.AckBindsDigest = ""
		existing.AckMissing = nil
		existing.BindsDigest = bindsDigest
		return
	}
	r.entries[key] = &unverifiedMountEntry{
		RuntimeName: runtimeName,
		ContainerID: a.ContainerID,
		Agent:       a,
		BindsDigest: bindsDigest,
		MarkedAt:    time.Now().UTC(),
	}
}

// ClearContainer removes any hold/acknowledgement entry for (runtimeName, containerID).
func (r *unverifiedMountRegistry) ClearContainer(runtimeName, containerID string) {
	if r == nil || runtimeName == "" || containerID == "" {
		return
	}
	r.mu.Lock()
	delete(r.entries, failureKey(runtimeName, containerID))
	r.mu.Unlock()
}

// ClearMatching removes any hold/acknowledgement entries matching (id, projectID).
func (r *unverifiedMountRegistry) ClearMatching(id, projectID string) {
	if r == nil || id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, e := range r.entries {
		if matchesUnverifiedEntry(e.Agent, id, projectID) {
			delete(r.entries, key)
		}
	}
}

// Prune removes entries for containers no longer listed by their runtime,
// while preserving all entries on runtimes whose List call failed (unlisted).
func (r *unverifiedMountRegistry) Prune(seen, unlisted map[string]bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.entries {
		if seen[key] || unlisted[runtimeOfKey(key)] {
			continue
		}
		delete(r.entries, key)
	}
}

// CheckContainer returns the active (unacknowledged) hold for (runtimeName,
// containerID), if any.
func (r *unverifiedMountRegistry) CheckContainer(runtimeName, containerID string) (*unverifiedMountEntry, bool) {
	if r == nil || runtimeName == "" || containerID == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[failureKey(runtimeName, containerID)]
	if !ok || e.Acknowledged {
		return nil, false
	}
	return e.clone(), true
}

// CheckAgent returns an active (unacknowledged) hold matching (id, projectID)
// using matchesAgent-equivalent semantics.
func (r *unverifiedMountRegistry) CheckAgent(id, projectID string) (*unverifiedMountEntry, bool) {
	if r == nil || id == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, e := range r.entries {
		if e.Acknowledged {
			continue
		}
		if matchesUnverifiedEntry(e.Agent, id, projectID) {
			return e.clone(), true
		}
	}
	return nil, false
}

// matchesUnverifiedEntry matches a held container's AgentInfo against a
// request's (id, projectID) using matchesAgent parity, while failing closed
// for legacy pre-label containers that carry no project identity at all.
func matchesUnverifiedEntry(a api.AgentInfo, id, projectID string) bool {
	if id == "" {
		return false
	}
	nameMatch := a.Name == id || a.ContainerID == id || a.Slug == id ||
		(a.Labels != nil && a.Labels["scion.name"] == id)
	if !nameMatch {
		return false
	}
	if projectID == "" {
		return true
	}
	// Legacy pre-label containers may have no project identity fields or
	// labels at all; fail closed rather than allowing a request with a
	// projectId to bypass the hold.
	hasProjectIdentity := a.ProjectID != "" || a.Project != "" || a.ProjectPath != "" ||
		projectkeys.ProjectIDFromLabels(a.Labels) != "" ||
		projectkeys.ProjectNameFromLabels(a.Labels) != "" ||
		projectkeys.ProjectPathFromLabels(a.Labels) != ""
	if !hasProjectIdentity {
		return true
	}
	return agent.EntryInProject(a, projectID)
}

// unverifiedMountTracker returns the Server's unverified-mount registry,
// initializing it lazily so struct-literal test servers remain safe.
func (s *Server) unverifiedMountTracker() *unverifiedMountRegistry {
	if reg := s.unverifiedMounts.Load(); reg != nil {
		return reg
	}
	s.unverifiedMountsOnce.Do(func() {
		s.unverifiedMounts.CompareAndSwap(nil, newUnverifiedMountRegistry())
	})
	return s.unverifiedMounts.Load()
}

// UnverifiedMountChecker is an optional interface implemented by Server so
// ControlChannelClient can refuse PTY attach streams for held containers.
type UnverifiedMountChecker interface {
	IsContainerMountsUnverified(runtimeName, containerID, slug, projectID string) bool
}

var _ UnverifiedMountChecker = (*Server)(nil)

// IsContainerMountsUnverified reports whether the resolved container (or
// agent identity) is currently held unverified.
func (s *Server) IsContainerMountsUnverified(runtimeName, containerID, slug, projectID string) bool {
	reg := s.unverifiedMountTracker()
	if _, held := reg.CheckContainer(runtimeName, containerID); held {
		return true
	}
	if _, held := reg.CheckAgent(slug, projectID); held {
		return true
	}
	return false
}

// refuseIfMountsUnverified checks whether an agent matching (id, projectID) is
// held unverified and, if so, writes a 409 agent_mounts_unverified response.
func (s *Server) refuseIfMountsUnverified(w http.ResponseWriter, op, id, projectID string) bool {
	entry, held := s.unverifiedMountTracker().CheckAgent(id, projectID)
	if !held {
		return false
	}
	s.logUnverifiedMountRefusal(op, id, projectID, entry)
	AgentMountsUnverified(w, unverifiedAgentLabel(id, entry), entry.MissingIndices)
	return true
}

// refuseIfContainerMountsUnverified checks both the primary (runtimeName,
// containerID) key and secondary (id, projectID) match and, if held
// unverified, writes a 409 agent_mounts_unverified response.
func (s *Server) refuseIfContainerMountsUnverified(w http.ResponseWriter, op, runtimeName, containerID, id, projectID string) bool {
	reg := s.unverifiedMountTracker()
	entry, held := reg.CheckContainer(runtimeName, containerID)
	if !held {
		entry, held = reg.CheckAgent(id, projectID)
	}
	if !held {
		return false
	}
	s.logUnverifiedMountRefusal(op, id, projectID, entry)
	AgentMountsUnverified(w, unverifiedAgentLabel(id, entry), entry.MissingIndices)
	return true
}

func (s *Server) logUnverifiedMountRefusal(op, id, projectID string, entry *unverifiedMountEntry) {
	volIdx := 0
	if len(entry.MissingIndices) > 0 {
		volIdx = entry.MissingIndices[0]
	}
	log := s.agentLifecycleLog
	if log == nil {
		log = slog.Default()
	}
	log.Warn("Refusing operation on agent held unverified due to missing host bind mount source",
		"operation", op,
		"agent", unverifiedAgentLabel(id, entry),
		"project_id", projectID,
		"runtime", entry.RuntimeName,
		"container", entry.ContainerID,
		"volume_index", volIdx,
		"missing_indices", entry.MissingIndices,
	)
}

func unverifiedAgentLabel(fallback string, entry *unverifiedMountEntry) string {
	if entry != nil {
		if entry.Agent.Slug != "" {
			return entry.Agent.Slug
		}
		if entry.Agent.Name != "" {
			return entry.Agent.Name
		}
	}
	return fallback
}

func runtimeNameForMatch(match agentMatch, mgr agent.Manager) string {
	if match.runtime != nil {
		return match.runtime.Name()
	}
	if rt := managerRuntimeOf(match.manager); rt != nil {
		return rt.Name()
	}
	if rt := managerRuntimeOf(mgr); rt != nil {
		return rt.Name()
	}
	return match.entry.Runtime
}

func (s *Server) clearStoppedUnverifiedHold(res stopResolution, id, projectID string) {
	rtName := runtimeNameForMatch(res.match, res.mgr)
	if rtName != "" && res.match.containerID != "" {
		s.unverifiedMountTracker().ClearContainer(rtName, res.match.containerID)
		return
	}
	s.unverifiedMountTracker().ClearMatching(id, projectID)
}

// acknowledgeAgentMounts handles POST /api/v1/agents/{id}/acknowledge-mounts.
// It performs a live InspectBindMounts + VerifyRunningContainerBinds check:
//   - ErrControlPathMount: refuses the acknowledgement and stops the container
//     immediately.
//   - Non-ENOENT ErrMountsUnverifiable: refuses the acknowledgement.
//   - nil: clears any existing hold cleanly.
//   - *scionrt.MissingBindSourceError: records an in-memory acknowledgement
//     bound to the current (bindsDigest, missingIndices) and emits an audit log.
func (s *Server) acknowledgeAgentMounts(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	var req AcknowledgeMountsRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			BadRequest(w, "Invalid request body")
			return
		}
	}

	result, err := s.LookupAgent(ctx, id, projectID)
	if err != nil {
		if errors.Is(err, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, err, id, "acknowledge_mounts", "")
			return
		}
		NotFound(w, "Agent")
		return
	}
	if result == nil || result.ContainerID == "" {
		NotFound(w, "Agent")
		return
	}

	rt := result.Runtime
	rtName := result.RuntimeName
	if rtName == "" && rt != nil {
		rtName = rt.Name()
	}
	agentInfo := api.AgentInfo{
		Name:        id,
		Slug:        id,
		ContainerID: result.ContainerID,
		ProjectID:   projectID,
	}
	// Preserve richer metadata from any existing hold entry when available.
	if existing, ok := s.unverifiedMountTracker().CheckContainer(rtName, result.ContainerID); ok {
		agentInfo = existing.Agent
	}

	log := s.agentLifecycleLog
	if log == nil {
		log = slog.Default()
	}

	insp, ok := rt.(scionrt.MountInspector)
	if !ok {
		s.unverifiedMountTracker().ClearContainer(rtName, result.ContainerID)
		writeJSON(w, http.StatusOK, AcknowledgeMountsResponse{
			Status:         "verified",
			Agent:          unverifiedAgentLabel(id, &unverifiedMountEntry{Agent: agentInfo}),
			ContainerID:    result.ContainerID,
			AcknowledgedBy: req.ActorID,
			AcknowledgedAt: time.Now().UTC(),
		})
		return
	}

	ib, inspectErr := insp.InspectBindMounts(ctx, result.ContainerID)
	if inspectErr != nil {
		log.Warn("Acknowledge mounts refused: failed to inspect container bind mounts",
			"agent", id, "project_id", projectID, "runtime", rtName, "container", result.ContainerID, "actor_id", req.ActorID)
		Conflict(w, "Cannot acknowledge mounts: failed to inspect container bind mounts")
		return
	}

	verifyErr := scionrt.VerifyRunningContainerBinds(ib)
	switch {
	case verifyErr == nil:
		s.unverifiedMountTracker().ClearContainer(rtName, result.ContainerID)
		now := time.Now().UTC()
		log.Info("Acknowledge mounts: container mounts verified cleanly; hold cleared",
			"agent", unverifiedAgentLabel(id, &unverifiedMountEntry{Agent: agentInfo}),
			"project_id", projectID,
			"runtime", rtName,
			"container", result.ContainerID,
			"actor_id", req.ActorID,
			"acknowledged_at", now,
		)
		writeJSON(w, http.StatusOK, AcknowledgeMountsResponse{
			Status:         "verified",
			Agent:          unverifiedAgentLabel(id, &unverifiedMountEntry{Agent: agentInfo}),
			ContainerID:    result.ContainerID,
			AcknowledgedBy: req.ActorID,
			AcknowledgedAt: now,
		})
		return

	case errors.Is(verifyErr, brokercontrol.ErrControlPathMount):
		// Revoke any prior acknowledgement and keep the container actively held
		// until rt.Stop succeeds so a failed stop never leaves a violating
		// container unblocked.
		s.unverifiedMountTracker().HoldUnacknowledged(rtName, agentInfo, scionrt.BindMountsDigest(ib.Reported))
		log.Warn("Acknowledge mounts refused: container mounts reach a Runtime Broker control path; stopping container immediately",
			"agent", unverifiedAgentLabel(id, &unverifiedMountEntry{Agent: agentInfo}),
			"project_id", projectID,
			"runtime", rtName,
			"container", result.ContainerID,
			"actor_id", req.ActorID,
			"code", brokercontrol.ErrorCode,
		)
		stopCtx, cancel := context.WithTimeout(context.Background(), controlPathSweepCallTimeout)
		stopErr := rt.Stop(stopCtx, scionrt.RunRef{ID: result.ContainerID})
		cancel()
		if stopErr != nil {
			log.Error("Acknowledge mounts: failed to stop violating container",
				"agent", id, "runtime", rtName, "container", result.ContainerID, "error", stopErr)
			writeError(w, http.StatusConflict, brokercontrol.ErrorCode,
				"Cannot acknowledge mounts: container mounts reach a Runtime Broker control path; failed to stop violating container", nil)
			return
		}
		s.unverifiedMountTracker().ClearContainer(rtName, result.ContainerID)
		writeError(w, http.StatusConflict, brokercontrol.ErrorCode,
			"Cannot acknowledge mounts: container mounts reach a Runtime Broker control path; container stopped", nil)
		return

	default:
		var mbe *scionrt.MissingBindSourceError
		if errors.As(verifyErr, &mbe) {
			digest := scionrt.BindMountsDigest(ib.Reported)
			now := s.unverifiedMountTracker().Acknowledge(rtName, agentInfo, digest, mbe.MissingIndices, req.ActorID)
			log.Info("Acknowledge mounts: operator acknowledged missing host bind source hold",
				"agent", unverifiedAgentLabel(id, &unverifiedMountEntry{Agent: agentInfo}),
				"project_id", projectID,
				"runtime", rtName,
				"container", result.ContainerID,
				"actor_id", req.ActorID,
				"volume_index", mbe.VolumeIndex,
				"missing_indices", mbe.MissingIndices,
				"binds_digest", digest,
				"acknowledged_at", now,
			)
			writeJSON(w, http.StatusOK, AcknowledgeMountsResponse{
				Status:         "acknowledged",
				Agent:          unverifiedAgentLabel(id, &unverifiedMountEntry{Agent: agentInfo}),
				ContainerID:    result.ContainerID,
				MissingIndices: slices.Clone(mbe.MissingIndices),
				BindsDigest:    digest,
				AcknowledgedBy: req.ActorID,
				AcknowledgedAt: now,
			})
			return
		}
		log.Warn("Acknowledge mounts refused: container mounts are unverifiable for a non-missing-source reason",
			"agent", id, "project_id", projectID, "runtime", rtName, "container", result.ContainerID, "actor_id", req.ActorID)
		Conflict(w, "Cannot acknowledge mounts: container mounts are unverifiable for a reason other than a missing host bind source")
		return
	}
}
