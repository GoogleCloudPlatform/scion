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
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

// wakeListPending returns the indexes of journal WakeList items that were
// drained by convert and still need to be resumed.
func wakeListPending(j *Journal) []int {
	if j == nil {
		return nil
	}
	var out []int
	for i := range j.WakeList {
		if j.WakeList[i].wakePending() {
			out = append(out, i)
		}
	}
	return out
}

// resolveWakeTargets validates and resolves the registered flat Runtime Broker
// instances required by every pending WakeList item. It fails closed with
// RefuseWakeTargetInvalid if any pending item names a TargetInstanceKey that is
// absent from j.Register or has no BrokerID, or if no registered flat instance
// resolves for the pending set.
func resolveWakeTargets(j *Journal) ([]RegisterItem, map[string]string, *Refusal) {
	if j == nil {
		return nil, nil, refuse(RefuseWakeTargetInvalid)
	}
	regByKey := make(map[string]RegisterItem, len(j.Register))
	allValid := make([]RegisterItem, 0, len(j.Register))
	for _, reg := range j.Register {
		if reg.Key != "" && reg.BrokerID != "" {
			regByKey[reg.Key] = reg
			allValid = append(allValid, reg)
		}
	}
	neededKeys := map[string]bool{}
	needAll := false
	for _, idx := range wakeListPending(j) {
		k := j.WakeList[idx].TargetInstanceKey
		if k == "" {
			needAll = true
			continue
		}
		if _, ok := regByKey[k]; !ok {
			ref := refuse(RefuseWakeTargetInvalid)
			ref.Keys = []string{k}
			return nil, nil, ref
		}
		neededKeys[k] = true
	}
	var targets []RegisterItem
	keyToBroker := make(map[string]string, len(regByKey))
	for _, reg := range allValid {
		keyToBroker[reg.Key] = reg.BrokerID
		if needAll || neededKeys[reg.Key] {
			targets = append(targets, reg)
		}
	}
	if len(targets) == 0 {
		return nil, nil, refuse(RefuseWakeTargetInvalid)
	}
	return targets, keyToBroker, nil
}

type drainCandidate struct {
	entry        AgentEntry
	neverSuspend bool
}

// listDrainCandidates lists non-terminal agents bound to brokerID and splits
// them into drainable running agents, already-suspended adoptable agents, and
// other blocking non-terminal agents (e.g. provisioning/starting/stopping).
func (r *run) listDrainCandidates(brokerID string) (running []drainCandidate, adoptable []AgentEntry, blocking []AgentEntry, ref *Refusal) {
	opts := &hubclient.ListAgentsOptions{RuntimeBrokerID: brokerID}
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page == maxAgentPages {
			return nil, nil, nil, refuse(RefuseHubRequest)
		}
		resp, err := r.env.Client.Agents().List(r.ctx, opts)
		if err == nil && resp == nil {
			err = errEmptyResponse
		}
		if err != nil {
			return nil, nil, nil, refuseHub(RefuseHubRequest, err)
		}
		for _, a := range resp.Agents {
			if seen[a.ID] {
				continue
			}
			seen[a.ID] = true
			profile := ""
			if a.AppliedConfig != nil {
				profile = a.AppliedConfig.Profile
			}
			slug := a.Slug
			if slug == "" {
				slug = a.Name
			}
			entry := AgentEntry{
				ID:         a.ID,
				Name:       a.Name,
				Slug:       slug,
				ProjectID:  a.ProjectID,
				Project:    a.Project,
				Phase:      a.Phase,
				ProfileRef: ProfileRef{Profile: profile},
			}
			switch {
			case isTerminalPhase(a.Phase):
				// Skipped terminal agents are recorded by drainedCollect.
			case isAdoptablePhase(a.Phase):
				adoptable = append(adoptable, entry)
			case state.Phase(a.Phase) == state.PhaseRunning:
				running = append(running, drainCandidate{
					entry:        entry,
					neverSuspend: strings.EqualFold(strings.TrimSpace(a.SuspendPolicy), "never"),
				})
			default:
				blocking = append(blocking, entry)
			}
		}
		if resp.Page.NextCursor == "" || resp.Page.NextCursor == opts.Page.Cursor {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}
	sortEntries := func(items []AgentEntry) {
		sort.Slice(items, func(i, j int) bool {
			a, b := items[i], items[j]
			if a.Project != b.Project {
				return a.Project < b.Project
			}
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			return a.ID < b.ID
		})
	}
	sort.Slice(running, func(i, j int) bool {
		a, b := running[i].entry, running[j].entry
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
	sortEntries(adoptable)
	sortEntries(blocking)
	return running, adoptable, blocking, nil
}

// reconcileWakeListDrain settles any existing WakeList entries whose Drain
// step is not yet StepDone against the live running and adoptable sets:
//   - An item still in runningSet is left for drainRunningAgents when draining.
//   - A StepStarted item now in adoptableSet completed its suspend on the Hub
//     and advances to Drain=StepDone (remaining eligible to wake).
//   - A StepPending item not in runningSet (e.g. policy-refused earlier and
//     handled manually by the operator) or a StepStarted item in neither set
//     (stopped/deleted before drain finished) is settled terminally as
//     WakeOutcomeSkipped (Drain=StepDone, Wake=StepDone) so it neither leaves
//     Journal.HasStarted() true nor gets suspended or woken later.
func (r *run) reconcileWakeListDrain(runningSet, adoptableSet map[string]bool) *Refusal {
	if r.j == nil || len(r.j.WakeList) == 0 {
		return nil
	}
	changed := false
	for i := range r.j.WakeList {
		it := &r.j.WakeList[i]
		if it.Drain.State == StepDone {
			continue
		}
		if runningSet[it.AgentID] {
			continue
		}
		if it.Drain.State == StepStarted && adoptableSet[it.AgentID] {
			it.Drain = ItemStatus{State: StepDone}
			changed = true
			continue
		}
		it.Drain = ItemStatus{State: StepDone}
		it.Wake = ItemStatus{State: StepDone}
		it.Outcome = WakeOutcomeSkipped
		changed = true
	}
	if changed {
		return r.save()
	}
	return nil
}

// reconcileWakeListAfterCollect reconciles any leftover non-done Drain entries
// when --apply resumes without --drain after an interrupted or refused drain.
func (r *run) reconcileWakeListAfterCollect(adoptable []AgentEntry) *Refusal {
	if r.j == nil || len(r.j.WakeList) == 0 {
		return nil
	}
	adoptableSet := make(map[string]bool, len(adoptable))
	for _, a := range adoptable {
		adoptableSet[a.ID] = true
	}
	return r.reconcileWakeListDrain(nil, adoptableSet)
}

// drainRunningAgents suspends running agents bound to legacyID before adoption
// and records them in Journal.WakeList so they can be resumed once the flat
// Runtime Broker instance is online. Prechecks (blocking phases, never-suspend
// policy unless force is set, Hub prechecks, and adoption runtime support) all
// run before any agent is suspended.
func (r *run) drainRunningAgents(st *applyState, legacyID string, force bool) (int, *Refusal) {
	running, adoptable, blocking, ref := r.listDrainCandidates(legacyID)
	if ref != nil {
		return 0, ref
	}
	if len(blocking) > 0 {
		ref := refuse(RefuseNotDrained)
		ref.Agents = blocking
		return 0, ref
	}
	if !force {
		var neverAgents []AgentEntry
		for _, c := range running {
			if c.neverSuspend {
				neverAgents = append(neverAgents, c.entry)
			}
		}
		if len(neverAgents) > 0 {
			ref := refuse(RefuseNeverSuspend)
			ref.Agents = neverAgents
			return 0, ref
		}
	}

	runningSet := make(map[string]bool, len(running))
	for _, c := range running {
		runningSet[c.entry.ID] = true
	}
	adoptableSet := make(map[string]bool, len(adoptable))
	for _, a := range adoptable {
		adoptableSet[a.ID] = true
	}

	// Reconcile any existing WakeList entries from a prior interrupted or
	// policy-refused drain before deciding what to suspend.
	if sref := r.reconcileWakeListDrain(runningSet, adoptableSet); sref != nil {
		return 0, sref
	}
	if len(running) == 0 {
		return 0, nil
	}

	// Validate Hub prechecks and adoption support for all adoptable + to-drain
	// agents BEFORE suspending any running agent.
	if _, ref := r.applyPrechecks(st); ref != nil {
		return 0, ref
	}
	allAdoptable := make([]AgentEntry, 0, len(adoptable)+len(running))
	allAdoptable = append(allAdoptable, adoptable...)
	for _, c := range running {
		allAdoptable = append(allAdoptable, c.entry)
	}
	if ref := r.applyPrecheckAdoption(st, allAdoptable); ref != nil {
		return 0, ref
	}
	if force {
		if _, ok := r.env.Client.Agents().(hubclient.LifecycleOptionsSuspender); !ok {
			return 0, refuse(RefuseHubRequest)
		}
	}

	// Create/load the journal before suspending so every suspended agent is
	// durably recorded in WakeList even if a later suspend or crash interrupts.
	if ref := r.applyBegin(st); ref != nil {
		return 0, ref
	}
	if ref := r.recordWakeList(st, running); ref != nil {
		return 0, ref
	}

	drained := 0
	for i := range r.j.WakeList {
		it := &r.j.WakeList[i]
		if it.Drain.State == StepDone || !runningSet[it.AgentID] {
			continue
		}
		it.Drain = ItemStatus{State: StepStarted}
		if sref := r.save(); sref != nil {
			return drained, sref
		}
		if err := callConvertSuspend(r.ctx, r.env.Client.Agents(), it.AgentID, force); err != nil {
			var failRef *Refusal
			switch {
			case apiclient.IsAgentNeverSuspendError(err):
				failRef = refuse(RefuseNeverSuspend)
				failRef.Agents = []AgentEntry{wakeItemAgentEntry(*it, string(state.PhaseRunning))}
				it.Drain = ItemStatus{State: StepPending, Error: fixedError(failRef)}
			case apiclient.IsForceSuspendForbiddenError(err):
				failRef = refuse(RefuseForceSuspendDenied)
				failRef.Agents = []AgentEntry{wakeItemAgentEntry(*it, string(state.PhaseRunning))}
				it.Drain = ItemStatus{State: StepPending, Error: fixedError(failRef)}
			default:
				failRef = refuseHub(RefuseHubRequest, err)
				it.Drain.Error = fixedError(failRef)
			}
			if sref := r.save(); sref != nil {
				return drained, sref
			}
			return drained, failRef
		}
		it.Drain = ItemStatus{State: StepDone}
		if sref := r.save(); sref != nil {
			return drained, sref
		}
		drained++
	}
	return drained, nil
}

// recordWakeList appends running agents to Journal.WakeList idempotently.
func (r *run) recordWakeList(st *applyState, running []drainCandidate) *Refusal {
	existing := make(map[string]bool, len(r.j.WakeList))
	for _, it := range r.j.WakeList {
		existing[it.AgentID] = true
	}
	changed := false
	for _, c := range running {
		if existing[c.entry.ID] {
			continue
		}
		slug := c.entry.Slug
		if slug == "" {
			slug = c.entry.Name
		}
		r.j.WakeList = append(r.j.WakeList, WakeListItem{
			AgentID:           c.entry.ID,
			ProjectID:         c.entry.ProjectID,
			Project:           c.entry.Project,
			Slug:              slug,
			Name:              c.entry.Name,
			TargetInstanceKey: resolveAdoptedInstanceKey(st.plan, st.insts, c.entry.Profile),
			Drain:             ItemStatus{State: StepPending},
			Wake:              ItemStatus{State: StepPending},
		})
		existing[c.entry.ID] = true
		changed = true
	}
	if changed {
		return r.save()
	}
	return nil
}

func callConvertSuspend(ctx context.Context, agentSvc hubclient.AgentService, agentID string, force bool) error {
	if force {
		suspender, ok := agentSvc.(hubclient.LifecycleOptionsSuspender)
		if !ok {
			return errors.New("hub client does not support force suspend")
		}
		_, err := suspender.SuspendWithOptions(ctx, agentID, hubclient.LifecycleSuspendOptions{Force: true})
		return err
	}
	_, err := agentSvc.Suspend(ctx, agentID)
	return err
}

func wakeItemAgentEntry(it WakeListItem, phase string) AgentEntry {
	return AgentEntry{
		ID:        it.AgentID,
		Name:      it.Name,
		Slug:      it.Slug,
		ProjectID: it.ProjectID,
		Project:   it.Project,
		Phase:     phase,
	}
}

// wakeRunOutcome summarizes one invocation of wakePendingWithOnlineCheck.
type wakeRunOutcome struct {
	waiting     bool
	offlineKeys []string
	attempted   bool
}

// wakePendingWithOnlineCheck is the single choke point used by both co-located
// Pass 3 (colocatedCleanup) and remote `convert --wake` (Wake). It validates
// that every pending wake-list item resolves to a registered flat instance,
// verifies all required instances are online via onlineFn, validates each live
// agent's non-nil response, flat-broker/project binding, and phase, and settles
// each entry into an explicit terminal outcome (woken or gone) or returns a
// fixed refusal.
func (r *run) wakePendingWithOnlineCheck(onlineFn func(ctx context.Context, brokerID string) (bool, error)) (wakeRunOutcome, *Refusal) {
	if len(wakeListPending(r.j)) == 0 {
		return wakeRunOutcome{}, nil
	}
	if r.env.Client == nil {
		return wakeRunOutcome{}, refuse(RefuseHubRequest)
	}
	targets, keyToBroker, ref := resolveWakeTargets(r.j)
	if ref != nil {
		return wakeRunOutcome{}, ref
	}
	var offlineKeys []string
	for _, reg := range targets {
		online := false
		if onlineFn != nil && reg.BrokerID != "" {
			var err error
			if online, err = onlineFn(r.ctx, reg.BrokerID); err != nil {
				return wakeRunOutcome{}, refuseHub(RefuseHubRequest, err)
			}
		}
		if !online {
			offlineKeys = append(offlineKeys, reg.Key)
		}
	}
	if len(offlineKeys) > 0 {
		return wakeRunOutcome{waiting: true, offlineKeys: offlineKeys}, nil
	}
	if ref := r.wakePendingAgents(keyToBroker); ref != nil {
		return wakeRunOutcome{attempted: true}, ref
	}
	return wakeRunOutcome{attempted: true}, nil
}

// wakePendingAgents validates and resumes every pending WakeList item against
// the registered flat instances in keyToBroker.
func (r *run) wakePendingAgents(keyToBroker map[string]string) *Refusal {
	allBrokers := make(map[string]bool, len(keyToBroker))
	for _, bid := range keyToBroker {
		if bid != "" {
			allBrokers[bid] = true
		}
	}
	var failed []AgentEntry
	firstCode := ""
	firstHTTPStatus := 0
	recordFail := func(code string, httpStatus int, entry AgentEntry) {
		if firstCode == "" {
			firstCode = code
		}
		if firstHTTPStatus == 0 && httpStatus > 0 {
			firstHTTPStatus = httpStatus
		}
		failed = append(failed, entry)
	}

	for i := range r.j.WakeList {
		it := &r.j.WakeList[i]
		if !it.wakePending() {
			continue
		}
		allowedBrokers := allBrokers
		if it.TargetInstanceKey != "" {
			bid := keyToBroker[it.TargetInstanceKey]
			if bid == "" {
				failRef := refuse(RefuseWakeTargetInvalid)
				it.Wake = ItemStatus{State: StepPending, Error: fixedError(failRef)}
				if sref := r.save(); sref != nil {
					return sref
				}
				recordFail(RefuseWakeTargetInvalid, 0, wakeItemAgentEntry(*it, ""))
				continue
			}
			allowedBrokers = map[string]bool{bid: true}
		}

		it.Wake = ItemStatus{State: StepStarted}
		if sref := r.save(); sref != nil {
			return sref
		}
		ag, err := r.env.Client.Agents().Get(r.ctx, it.AgentID)
		if err == nil && ag == nil {
			err = errEmptyResponse
		}
		if err != nil {
			if apiclient.IsNotFoundError(err) {
				it.Wake = ItemStatus{State: StepDone}
				it.Outcome = WakeOutcomeGone
				if sref := r.save(); sref != nil {
					return sref
				}
				continue
			}
			failRef := refuseHub(RefuseWakeFailed, err)
			it.Wake = ItemStatus{State: StepPending, Error: fixedError(failRef)}
			if sref := r.save(); sref != nil {
				return sref
			}
			recordFail(RefuseWakeFailed, failRef.HTTPStatus, wakeItemAgentEntry(*it, ""))
			continue
		}
		if ag.RuntimeBrokerID == "" || !allowedBrokers[ag.RuntimeBrokerID] || (it.ProjectID != "" && ag.ProjectID != it.ProjectID) {
			failRef := refuse(RefuseWakeBindingMismatch)
			it.Wake = ItemStatus{State: StepPending, Error: fixedError(failRef)}
			if sref := r.save(); sref != nil {
				return sref
			}
			recordFail(RefuseWakeBindingMismatch, 0, wakeItemAgentEntry(*it, ag.Phase))
			continue
		}
		phase := state.Phase(ag.Phase)
		if phase == state.PhaseRunning || phase == state.PhaseStarting {
			it.Wake = ItemStatus{State: StepDone}
			it.Outcome = WakeOutcomeWoken
			if sref := r.save(); sref != nil {
				return sref
			}
			continue
		}
		if phase != state.PhaseSuspended {
			failRef := refuse(RefuseWakeFailed)
			it.Wake = ItemStatus{State: StepPending, Error: fixedError(failRef)}
			if sref := r.save(); sref != nil {
				return sref
			}
			recordFail(RefuseWakeFailed, 0, wakeItemAgentEntry(*it, ag.Phase))
			continue
		}
		if _, err := r.env.Client.Agents().Start(r.ctx, it.AgentID); err != nil {
			if apiclient.IsNotFoundError(err) {
				it.Wake = ItemStatus{State: StepDone}
				it.Outcome = WakeOutcomeGone
				if sref := r.save(); sref != nil {
					return sref
				}
				continue
			}
			failRef := refuseHub(RefuseWakeFailed, err)
			it.Wake = ItemStatus{State: StepPending, Error: fixedError(failRef)}
			if sref := r.save(); sref != nil {
				return sref
			}
			recordFail(RefuseWakeFailed, failRef.HTTPStatus, wakeItemAgentEntry(*it, string(state.PhaseSuspended)))
			continue
		}
		it.Wake = ItemStatus{State: StepDone}
		it.Outcome = WakeOutcomeWoken
		if sref := r.save(); sref != nil {
			return sref
		}
	}
	if len(failed) > 0 {
		ref := refuse(firstCode)
		ref.Agents = failed
		ref.HTTPStatus = firstHTTPStatus
		return ref
	}
	return nil
}

// Wake resumes the pending agents recorded in Journal.WakeList once the flat
// Runtime Broker instance(s) have reported online on the Hub. It is used after
// starting a converted remote Runtime Broker (and is also safe/idempotent on a
// co-located host after Pass 2 + server start).
func Wake(ctx context.Context, env *Env) (*Report, error) {
	lock, err := AcquireHostLock(env.GlobalDir)
	if err != nil {
		if errors.Is(err, ErrHostLockHeld) {
			return refused(ModeWake, nil, refuse(RefuseLockHeld))
		}
		return refused(ModeWake, nil, refuse(RefuseLocalWrite))
	}
	defer lock.Release()

	j, err := LoadJournal(env.GlobalDir)
	if err != nil {
		return refused(ModeWake, nil, refuse(RefuseLocalWrite))
	}
	if j == nil {
		return refused(ModeWake, nil, refuse(RefuseNoJournal))
	}
	if j.State != JournalApplied {
		return refused(ModeWake, j, refuse(RefuseWakeNotApplied))
	}
	if len(wakeListPending(j)) == 0 {
		rep := reportFrom(ModeWake, j)
		if len(j.WakeList) > 0 {
			rep.Notes = append(rep.Notes, NoteWakeDone)
		} else {
			rep.Notes = append(rep.Notes, NoteWakeEmpty)
		}
		return rep, nil
	}

	r := &run{ctx: ctx, env: env, j: j}
	out, ref := r.wakePendingWithOnlineCheck(func(ctx context.Context, brokerID string) (bool, error) {
		row, err := env.Client.RuntimeBrokers().Get(ctx, brokerID)
		if err != nil {
			return false, err
		}
		return row != nil && strings.EqualFold(row.Status, "online"), nil
	})
	if ref != nil {
		return refused(ModeWake, j, ref)
	}
	if out.waiting {
		offRef := refuse(RefuseWakeInstanceOffline)
		offRef.Keys = out.offlineKeys
		return refused(ModeWake, j, offRef)
	}
	rep := reportFrom(ModeWake, j)
	rep.Notes = append(rep.Notes, NoteWakeDone)
	return rep, nil
}
