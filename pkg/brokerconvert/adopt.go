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

package brokerconvert

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// Sentinel errors returned by CleanupAdoptedExitedContainers and runtime checks.
var (
	// ErrAdoptionUnsupported is returned when in-place adoption is requested
	// for a runtime that implements native runtime.Suspender (e.g. Substrate)
	// or is not a local container runtime (Docker/Podman).
	ErrAdoptionUnsupported = errors.New("in-place adoption of suspended agents is only supported on local container runtimes (docker, podman) without native suspend")
	// ErrAdoptedContainerRunning is returned when an adopted suspended agent
	// still has a running container on the local daemon.
	ErrAdoptedContainerRunning = errors.New("an adopted suspended agent still has a running container")
)

// isAdoptablePhase reports whether phase is eligible for in-place adoption
// during `scion runtime-broker convert`.
func isAdoptablePhase(phase string) bool {
	return state.Phase(phase) == state.PhaseSuspended
}

// isLocalContainerTargetType reports whether targetType is a local container
// runtime (Docker or Podman) that supports targeted exited-container cleanup
// during in-place adoption.
func isLocalContainerTargetType(targetType string) bool {
	switch strings.ToLower(strings.TrimSpace(targetType)) {
	case "docker", "podman":
		return true
	}
	return false
}

// IsRuntimeSuspender reports whether rt implements native runtime.Suspender
// (such as SubstrateRuntime, where deleting the runtime object would destroy
// checkpointed state).
func IsRuntimeSuspender(rt scionrt.Runtime) bool {
	_, ok := scionrt.AsSuspender(rt)
	return ok
}

// CheckRuntimeSupportsAdoption verifies that rt is a non-Suspender local
// container runtime (Docker or Podman).
func CheckRuntimeSupportsAdoption(rt scionrt.Runtime) error {
	if rt == nil || IsRuntimeSuspender(rt) || !isLocalContainerTargetType(rt.Name()) {
		return ErrAdoptionUnsupported
	}
	return nil
}

// CleanupAdoptedExitedContainers removes exited legacy containers for the
// journaled adopted suspended agents on a local container runtime (Docker or
// Podman). It matches strictly:
//   - scion.agent=true
//   - empty scion.runtime_broker_id
//   - non-running / exited status
//   - agent_id in adoptedAgentIDs
//
// It refuses with ErrAdoptionUnsupported if rt implements runtime.Suspender or
// is not Docker/Podman, refuses with ErrAdoptedContainerRunning if any adopted
// agent still has a running container, and NEVER touches unknown or unlabeled
// containers outside adoptedAgentIDs.
func CleanupAdoptedExitedContainers(ctx context.Context, rt scionrt.Runtime, adoptedAgentIDs map[string]bool) error {
	if len(adoptedAgentIDs) == 0 {
		return nil
	}
	if err := CheckRuntimeSupportsAdoption(rt); err != nil {
		return err
	}
	objects, err := rt.List(ctx, map[string]string{"scion.agent": "true"})
	if err != nil {
		return fmt.Errorf("listing containers for adoption cleanup: %w", err)
	}

	var toRemove []scionrt.RunRef
	for _, o := range objects {
		if o.Labels["scion.agent"] != "true" {
			continue
		}
		// Never touch containers already owned by a flat Runtime Broker.
		if o.Labels[api.LabelRuntimeBrokerID] != "" {
			continue
		}
		agentID := o.Labels[api.LabelAgentID]
		if agentID == "" {
			agentID = o.ID
		}
		if agentID == "" || !adoptedAgentIDs[agentID] {
			// Unknown or non-adopted container: leave completely untouched so
			// flatOwnershipPreflight remains strictly fail-closed.
			continue
		}
		if !isExitedContainer(o) {
			return fmt.Errorf("%w: agent %s container %s (status %q, phase %q)",
				ErrAdoptedContainerRunning, agentID, o.ContainerID, o.ContainerStatus, o.Phase)
		}
		if o.ContainerID != "" {
			toRemove = append(toRemove, scionrt.RunRef{ID: o.ContainerID, RunID: o.RunID})
		}
	}

	for _, ref := range toRemove {
		if err := rt.Delete(ctx, ref); err != nil {
			return fmt.Errorf("removing exited legacy container %s: %w", ref.ID, err)
		}
	}
	return nil
}

// isExitedContainer reports whether a Docker/Podman container is clearly
// non-running / exited. Any running, restarting, paused, or unrecognized status
// returns false (fail closed).
func isExitedContainer(o api.AgentInfo) bool {
	status := strings.ToLower(strings.TrimSpace(o.ContainerStatus))
	phase := strings.ToLower(strings.TrimSpace(o.Phase))

	if phase == "running" ||
		strings.HasPrefix(status, "up") ||
		status == "running" ||
		strings.HasPrefix(status, "restarting") ||
		strings.HasPrefix(status, "paused") {
		return false
	}
	if strings.HasPrefix(status, "exited") ||
		status == "stopped" ||
		status == "dead" ||
		status == "created" ||
		phase == "stopped" {
		return true
	}
	return false
}

// ListRunningLegacyContainers lists running scion agent containers on a local
// container runtime (Docker or Podman) that carry no flat Runtime Broker owner
// label. It is used by co-located convert to refuse up front before Pass 2
// writes settings or flatOwnershipPreflight is reached.
func ListRunningLegacyContainers(ctx context.Context, rt scionrt.Runtime) ([]AgentEntry, error) {
	if err := CheckRuntimeSupportsAdoption(rt); err != nil {
		return nil, err
	}
	objects, err := rt.List(ctx, map[string]string{"scion.agent": "true"})
	if err != nil {
		return nil, fmt.Errorf("listing containers for running legacy agents: %w", err)
	}
	var running []AgentEntry
	seen := map[string]bool{}
	for _, o := range objects {
		if o.Labels["scion.agent"] != "true" {
			continue
		}
		if o.Labels[api.LabelRuntimeBrokerID] != "" {
			continue
		}
		if isExitedContainer(o) {
			continue
		}
		id := o.Labels[api.LabelAgentID]
		if id == "" {
			id = o.ID
		}
		if id == "" {
			id = o.ContainerID
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := o.Name
		if name == "" {
			name = o.Labels["scion.name"]
		}
		running = append(running, AgentEntry{
			ID:        id,
			Name:      name,
			ProjectID: o.Labels["scion.project_id"],
			Phase:     string(state.PhaseRunning),
		})
	}
	sort.Slice(running, func(i, j int) bool {
		if running[i].Name != running[j].Name {
			return running[i].Name < running[j].Name
		}
		return running[i].ID < running[j].ID
	})
	return running, nil
}

func instanceTargetType(inst config.V1RuntimeBrokerInstanceConfig) string {
	if inst.RuntimeTarget == nil {
		return ""
	}
	return inst.RuntimeTarget.Type
}

// resolveAdoptedInstanceKey maps an adoptable suspended agent to its target
// planned instance key.
func resolveAdoptedInstanceKey(p *Plan, insts []config.V1RuntimeBrokerInstanceConfig, profile string) string {
	planned := make(map[string]bool, len(insts))
	for _, inst := range insts {
		planned[inst.Key] = true
	}
	if key := instanceFor(p, profile); planned[key] {
		return key
	}
	if len(insts) == 1 {
		return insts[0].Key
	}
	return ""
}

// applyPrecheckAdoption validates before any write that every adoptable
// suspended agent resolves to a planned instance whose runtime supports
// in-place adoption (Docker/Podman without native runtime.Suspender), and that
// the Hub client supports conversion adoption.
func (r *run) applyPrecheckAdoption(st *applyState, adoptable []AgentEntry) *Refusal {
	if len(adoptable) == 0 {
		return nil
	}
	if _, ok := r.env.Client.RuntimeBrokers().(hubclient.RuntimeBrokerConversionAdopter); !ok {
		return refuse(RefuseHubRequest)
	}
	instByKey := make(map[string]config.V1RuntimeBrokerInstanceConfig, len(st.insts))
	for _, inst := range st.insts {
		instByKey[inst.Key] = inst
	}
	checkedKeys := map[string]bool{}
	for _, a := range adoptable {
		key := resolveAdoptedInstanceKey(st.plan, st.insts, a.Profile)
		inst, ok := instByKey[key]
		if !ok {
			ref := refuse(RefuseAdoptionUnsupported)
			ref.Agents = []AgentEntry{a}
			return ref
		}
		if !isLocalContainerTargetType(instanceTargetType(inst)) {
			ref := refuse(RefuseAdoptionUnsupported)
			ref.Keys = []string{inst.Key}
			return ref
		}
		if !checkedKeys[inst.Key] {
			checkedKeys[inst.Key] = true
			if r.env.CheckAdoptionRuntime != nil {
				if err := r.env.CheckAdoptionRuntime(inst); err != nil {
					ref := refuse(RefuseAdoptionUnsupported)
					ref.Keys = []string{inst.Key}
					return ref
				}
			}
		}
	}
	return nil
}

// recordAdoptedAgents records adoptable suspended agents in the journal while
// preserving existing per-agent progress on crash-resume.
func (r *run) recordAdoptedAgents(st *applyState, adoptable []AgentEntry) *Refusal {
	if len(adoptable) == 0 {
		return nil
	}
	existing := make(map[string]bool, len(r.j.AdoptedAgents))
	for _, it := range r.j.AdoptedAgents {
		existing[it.AgentID] = true
	}
	changed := false
	for _, a := range adoptable {
		if existing[a.ID] {
			continue
		}
		key := resolveAdoptedInstanceKey(st.plan, st.insts, a.Profile)
		slug := a.Slug
		if slug == "" {
			slug = a.Name
		}
		r.j.AdoptedAgents = append(r.j.AdoptedAgents, AdoptedAgentItem{
			AgentID:           a.ID,
			ProjectID:         a.ProjectID,
			Project:           a.Project,
			Slug:              slug,
			Name:              a.Name,
			TargetInstanceKey: key,
			LegacyBrokerID:    r.j.LegacyBrokerID,
			OwnershipSeeded:   ItemStatus{State: StepPending},
			ContainerCleaned:  ItemStatus{State: StepPending},
			HubRepinned:       ItemStatus{State: StepPending},
		})
		existing[a.ID] = true
		changed = true
	}
	if changed {
		return r.save()
	}
	return nil
}

// recordSkippedAgents records non-adopted (terminal-phase) agents found on the
// legacy Runtime Broker in the journal while preserving idempotency on resume.
func (r *run) recordSkippedAgents(skipped []AgentEntry) *Refusal {
	if len(skipped) == 0 {
		return nil
	}
	existing := make(map[string]bool, len(r.j.SkippedAgents)+len(r.j.AdoptedAgents))
	for _, it := range r.j.AdoptedAgents {
		existing[it.AgentID] = true
	}
	for _, it := range r.j.SkippedAgents {
		existing[it.AgentID] = true
	}
	changed := false
	for _, a := range skipped {
		if existing[a.ID] {
			continue
		}
		slug := a.Slug
		if slug == "" {
			slug = a.Name
		}
		r.j.SkippedAgents = append(r.j.SkippedAgents, SkippedAgentItem{
			AgentID:   a.ID,
			ProjectID: a.ProjectID,
			Project:   a.Project,
			Slug:      slug,
			Name:      a.Name,
			Phase:     a.Phase,
			Reason:    SkippedReasonTerminal,
		})
		existing[a.ID] = true
		changed = true
	}
	if changed {
		return r.save()
	}
	return nil
}

// populateAdoptedTargets fills in FlatBrokerID, FlatRuntimeTargetID, and
// FlatRuntimeTargetType on each journaled AdoptedAgentItem after step 1
// registration completes.
func (r *run) populateAdoptedTargets(st *applyState) *Refusal {
	if len(r.j.AdoptedAgents) == 0 {
		return nil
	}
	regByKey := make(map[string]RegisterItem, len(r.j.Register))
	for _, reg := range r.j.Register {
		regByKey[reg.Key] = reg
	}
	typeByKey := make(map[string]string, len(st.insts))
	for _, inst := range st.insts {
		typeByKey[inst.Key] = instanceTargetType(inst)
	}
	changed := false
	for i := range r.j.AdoptedAgents {
		it := &r.j.AdoptedAgents[i]
		reg, ok := regByKey[it.TargetInstanceKey]
		if !ok || reg.BrokerID == "" || reg.RuntimeTargetID == "" {
			return refuse(RefuseHubRequest)
		}
		if it.FlatBrokerID != reg.BrokerID || it.FlatRuntimeTargetID != reg.RuntimeTargetID || it.FlatRuntimeTargetType != typeByKey[it.TargetInstanceKey] {
			it.FlatBrokerID = reg.BrokerID
			it.FlatRuntimeTargetID = reg.RuntimeTargetID
			it.FlatRuntimeTargetType = typeByKey[it.TargetInstanceKey]
			changed = true
		}
	}
	if changed {
		return r.save()
	}
	return nil
}

// applyAdoptLocal executes the host-local adoption steps while the legacy
// broker server is stopped:
//  1. Seed OwnershipStore records + slug reservations for each adopted agent.
//  2. Remove strictly matched exited legacy containers on Docker/Podman.
func (r *run) applyAdoptLocal(st *applyState) *Refusal {
	if len(r.j.AdoptedAgents) == 0 {
		return nil
	}
	// Step 1: Seed OwnershipStore for each adopted agent.
	for i := range r.j.AdoptedAgents {
		it := &r.j.AdoptedAgents[i]
		if it.OwnershipSeeded.State == StepDone {
			continue
		}
		it.OwnershipSeeded = ItemStatus{State: StepStarted}
		if ref := r.save(); ref != nil {
			return ref
		}
		if r.env.SeedOwnership == nil {
			ref := refuse(RefuseOwnershipSeed)
			it.OwnershipSeeded.Error = fixedError(ref)
			_ = r.save()
			return ref
		}
		if err := r.env.SeedOwnership(it.FlatBrokerID, it.ProjectID, it.AgentID, it.Slug); err != nil {
			ref := refuse(RefuseOwnershipSeed)
			it.OwnershipSeeded.Error = fixedError(ref)
			if sref := r.save(); sref != nil {
				return sref
			}
			return ref
		}
		it.OwnershipSeeded = ItemStatus{State: StepDone}
		if ref := r.save(); ref != nil {
			return ref
		}
	}

	// Step 2: Targeted exited-container cleanup per target instance.
	instByKey := make(map[string]config.V1RuntimeBrokerInstanceConfig, len(st.insts))
	for _, inst := range st.insts {
		instByKey[inst.Key] = inst
	}
	byKey := map[string][]int{}
	var keys []string
	for i := range r.j.AdoptedAgents {
		it := &r.j.AdoptedAgents[i]
		if it.ContainerCleaned.State == StepDone {
			continue
		}
		if _, exists := byKey[it.TargetInstanceKey]; !exists {
			keys = append(keys, it.TargetInstanceKey)
		}
		byKey[it.TargetInstanceKey] = append(byKey[it.TargetInstanceKey], i)
	}
	sort.Strings(keys)
	for _, key := range keys {
		idxs := byKey[key]
		inst, ok := instByKey[key]
		if !ok {
			return refuse(RefusePlanChanged)
		}
		agentSet := make(map[string]bool, len(idxs))
		for _, idx := range idxs {
			r.j.AdoptedAgents[idx].ContainerCleaned = ItemStatus{State: StepStarted}
			agentSet[r.j.AdoptedAgents[idx].AgentID] = true
		}
		if ref := r.save(); ref != nil {
			return ref
		}
		if r.env.CleanupAdoptedContainers == nil {
			ref := refuse(RefuseContainerCleanup)
			for _, idx := range idxs {
				r.j.AdoptedAgents[idx].ContainerCleaned.Error = fixedError(ref)
			}
			_ = r.save()
			return ref
		}
		if err := r.env.CleanupAdoptedContainers(r.ctx, inst, agentSet); err != nil {
			code := RefuseContainerCleanup
			switch {
			case errors.Is(err, ErrAdoptedContainerRunning):
				code = RefuseAdoptedContainerRunning
			case errors.Is(err, ErrAdoptionUnsupported):
				code = RefuseAdoptionUnsupported
			}
			ref := refuse(code)
			for _, idx := range idxs {
				r.j.AdoptedAgents[idx].ContainerCleaned.Error = fixedError(ref)
			}
			if sref := r.save(); sref != nil {
				return sref
			}
			return ref
		}
		for _, idx := range idxs {
			r.j.AdoptedAgents[idx].ContainerCleaned = ItemStatus{State: StepDone}
		}
		if ref := r.save(); ref != nil {
			return ref
		}
	}
	return nil
}

// applyAdoptHub executes Hub CAS repinning for all journaled adopted agents
// whose HubRepinned step is not yet done. Retries are idempotent on the Hub.
func (r *run) applyAdoptHub() *Refusal {
	if len(r.j.AdoptedAgents) == 0 {
		return nil
	}
	adopter, ok := r.env.Client.RuntimeBrokers().(hubclient.RuntimeBrokerConversionAdopter)
	if !ok {
		return refuse(RefuseHubRequest)
	}
	type targetGroup struct {
		flatBrokerID string
		targetID     string
		targetType   string
	}
	groups := map[targetGroup][]int{}
	var order []targetGroup
	for i := range r.j.AdoptedAgents {
		it := &r.j.AdoptedAgents[i]
		if it.HubRepinned.State == StepDone {
			continue
		}
		g := targetGroup{
			flatBrokerID: it.FlatBrokerID,
			targetID:     it.FlatRuntimeTargetID,
			targetType:   it.FlatRuntimeTargetType,
		}
		if _, exists := groups[g]; !exists {
			order = append(order, g)
		}
		groups[g] = append(groups[g], i)
	}
	for _, g := range order {
		idxs := groups[g]
		agentIDs := make([]string, 0, len(idxs))
		for _, idx := range idxs {
			r.j.AdoptedAgents[idx].HubRepinned = ItemStatus{State: StepStarted}
			agentIDs = append(agentIDs, r.j.AdoptedAgents[idx].AgentID)
		}
		if ref := r.save(); ref != nil {
			return ref
		}
		_, err := adopter.ApplyConversionAdoption(r.ctx, r.j.LegacyBrokerID, &hubclient.ConversionAdoptionRequest{
			FlatBrokerID:          g.flatBrokerID,
			FlatRuntimeTargetID:   g.targetID,
			FlatRuntimeTargetType: g.targetType,
			AgentIDs:              agentIDs,
		})
		if err != nil {
			ref := refuseHub(RefuseHubRequest, err)
			for _, idx := range idxs {
				r.j.AdoptedAgents[idx].HubRepinned.Error = fixedError(ref)
			}
			if sref := r.save(); sref != nil {
				return sref
			}
			return ref
		}
		for _, idx := range idxs {
			r.j.AdoptedAgents[idx].HubRepinned = ItemStatus{State: StepDone}
		}
		if ref := r.save(); ref != nil {
			return ref
		}
	}
	return nil
}

// checkAdoptedRollbackSafe verifies that no adopted agent has already recorded
// Runs on the flat instance's OwnershipStore before rollback mutates Hub or
// local state.
func (r *run) checkAdoptedRollbackSafe() *Refusal {
	if len(r.j.AdoptedAgents) == 0 || r.env.CheckAdoptedNotResumed == nil {
		return nil
	}
	var resumed []AgentEntry
	for _, a := range r.j.AdoptedAgents {
		if a.FlatBrokerID == "" || a.OwnershipSeeded.State == StepPending {
			continue
		}
		hasRuns, err := r.env.CheckAdoptedNotResumed(a.FlatBrokerID, a.ProjectID, a.AgentID)
		if err != nil {
			return refuse(RefuseLocalWrite)
		}
		if hasRuns {
			resumed = append(resumed, AgentEntry{
				ID:        a.AgentID,
				Name:      a.Name,
				Slug:      a.Slug,
				ProjectID: a.ProjectID,
			})
		}
	}
	if len(resumed) > 0 {
		ref := refuse(RefuseAdoptedAgentResumed)
		ref.Agents = resumed
		return ref
	}
	return nil
}

// rollbackAdoptedHub reverts Hub placement of journaled adopted agents back to
// unpinned LegacyBrokerID via RollbackConversionAdoption.
func (r *run) rollbackAdoptedHub() *Refusal {
	if r.j.Rollback == nil || len(r.j.Rollback.Adopted) == 0 {
		return nil
	}
	adopter, ok := r.env.Client.RuntimeBrokers().(hubclient.RuntimeBrokerConversionAdopter)
	if !ok {
		return refuse(RefuseHubRequest)
	}
	adoptedByID := make(map[string]AdoptedAgentItem, len(r.j.AdoptedAgents))
	for _, a := range r.j.AdoptedAgents {
		adoptedByID[a.AgentID] = a
	}
	type targetGroup struct {
		flatBrokerID string
		targetID     string
		targetType   string
	}
	groups := map[targetGroup][]int{}
	var order []targetGroup
	for i := range r.j.Rollback.Adopted {
		rb := &r.j.Rollback.Adopted[i]
		if rb.HubReverted.State == StepDone {
			continue
		}
		a, ok := adoptedByID[rb.AgentID]
		if !ok || a.HubRepinned.State == StepPending || a.FlatBrokerID == "" {
			rb.HubReverted = ItemStatus{State: StepDone}
			continue
		}
		g := targetGroup{
			flatBrokerID: a.FlatBrokerID,
			targetID:     a.FlatRuntimeTargetID,
			targetType:   a.FlatRuntimeTargetType,
		}
		if _, exists := groups[g]; !exists {
			order = append(order, g)
		}
		groups[g] = append(groups[g], i)
	}
	if len(order) == 0 {
		return r.save()
	}
	for _, g := range order {
		idxs := groups[g]
		agentIDs := make([]string, 0, len(idxs))
		for _, idx := range idxs {
			r.j.Rollback.Adopted[idx].HubReverted = ItemStatus{State: StepStarted}
			agentIDs = append(agentIDs, r.j.Rollback.Adopted[idx].AgentID)
		}
		if ref := r.save(); ref != nil {
			return ref
		}
		_, err := adopter.RollbackConversionAdoption(r.ctx, r.j.LegacyBrokerID, &hubclient.ConversionAdoptionRequest{
			FlatBrokerID:          g.flatBrokerID,
			FlatRuntimeTargetID:   g.targetID,
			FlatRuntimeTargetType: g.targetType,
			AgentIDs:              agentIDs,
		})
		if err != nil {
			ref := refuseHub(RefuseHubRequest, err)
			for _, idx := range idxs {
				r.j.Rollback.Adopted[idx].HubReverted.Error = fixedError(ref)
			}
			if sref := r.save(); sref != nil {
				return sref
			}
			return ref
		}
		for _, idx := range idxs {
			r.j.Rollback.Adopted[idx].HubReverted = ItemStatus{State: StepDone}
		}
		if ref := r.save(); ref != nil {
			return ref
		}
	}
	return nil
}

// rollbackAdoptedLocal removes seeded OwnershipStore entries for journaled
// adopted agents during local rollback.
func (r *run) rollbackAdoptedLocal() *Refusal {
	if r.j.Rollback == nil || len(r.j.Rollback.Adopted) == 0 {
		return nil
	}
	for i := range r.j.Rollback.Adopted {
		rb := &r.j.Rollback.Adopted[i]
		if rb.OwnershipRemoved.State == StepDone {
			continue
		}
		rb.OwnershipRemoved = ItemStatus{State: StepStarted}
		if ref := r.save(); ref != nil {
			return ref
		}
		if r.env.RemoveAdoptedOwnership != nil && rb.FlatBrokerID != "" {
			if err := r.env.RemoveAdoptedOwnership(rb.FlatBrokerID, rb.ProjectID, rb.AgentID); err != nil {
				ref := refuse(RefuseLocalWrite)
				rb.OwnershipRemoved.Error = fixedError(ref)
				if sref := r.save(); sref != nil {
					return sref
				}
				return ref
			}
		}
		rb.OwnershipRemoved = ItemStatus{State: StepDone}
		if ref := r.save(); ref != nil {
			return ref
		}
	}
	return nil
}
