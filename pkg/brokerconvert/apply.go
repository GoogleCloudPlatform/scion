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
	"time"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/capacityplan"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// isSystemGlobalProject reports whether p is the Hub's built-in system Global
// project. Both the reserved "global" slug and the server-set system/global
// labels must match so neither a user-registered project with slug "global"
// nor a non-global project with client-supplied labels can match.
func isSystemGlobalProject(p *hubclient.Project) bool {
	return p != nil &&
		config.IsGlobalProjectSlug(p.Slug) &&
		p.Labels[store.LabelSystemProject] == "true" &&
		p.Labels[store.LabelGlobalProject] == "true"
}

// recentHeartbeat is how recent a legacy row's heartbeat must be for an
// "online" status to count as a running server (P-4).
const recentHeartbeat = 2 * time.Minute

// Env is what apply, status and rollback use from the host and the Hub.
type Env struct {
	// GlobalDir is the global Scion directory.
	GlobalDir string
	// Client is the operator's Hub client.
	Client hubclient.Client
	// Register registers one planned instance (step 1): it loads or mints
	// the instance identity, registers and joins it, checks both
	// acknowledgements and only then saves its credentials. It returns
	// the Runtime Broker ID and the runtime target ID.
	Register func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig) (brokerID, runtimeTargetID string, err error)
	// ServerRunning is the local half of P-4: whether this host's server
	// (its Runtime Broker status endpoint) answers.
	ServerRunning func(ctx context.Context) bool
	// LoadInstances strictly reads the current server.broker.instances.
	LoadInstances func() ([]config.V1RuntimeBrokerInstanceConfig, error)
	// ReadSettings reads the global settings file, for the evidence copy.
	ReadSettings func() ([]byte, error)
	// WriteInstances and RemoveInstances are the config writer and its
	// inverse (config.WriteRuntimeBrokerInstances and
	// config.RemoveRuntimeBrokerInstances on GlobalDir).
	WriteInstances  func([]config.V1RuntimeBrokerInstanceConfig) error
	RemoveInstances func(expected []config.V1RuntimeBrokerInstanceConfig) error
	// BeforeMove, if set, runs for each instance after its row is
	// deregistered (or confirmed absent) and before its directory is
	// moved aside. An error stops the rollback before that move.
	BeforeMove func(globalDir, key string) error
	// SeedOwnership seeds an active OwnershipRecord (Runs: []) and slug
	// reservation in the flat instance's OwnershipStore for an adopted
	// suspended agent (ptone/scion#11760).
	SeedOwnership func(brokerID, projectID, agentID, slug string) error
	// CheckAdoptedNotResumed reports whether an adopted agent already has
	// recorded Runs (or left OwnershipStateActive) in the flat instance's
	// OwnershipStore, refusing rollback if true.
	CheckAdoptedNotResumed func(brokerID, projectID, agentID string) (hasRuns bool, err error)
	// RemoveAdoptedOwnership removes a seeded OwnershipRecord and slug
	// reservation from the flat instance's OwnershipStore on rollback.
	RemoveAdoptedOwnership func(brokerID, projectID, agentID string) error
	// CleanupAdoptedContainers removes exited legacy containers for the
	// adopted suspended agents on a Docker/Podman target instance.
	CleanupAdoptedContainers func(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, adoptedAgentIDs map[string]bool) error
	// CheckAdoptionRuntime verifies before any write that inst's runtime
	// supports in-place adoption (local Docker/Podman without native
	// runtime.Suspender). Optional; if nil, only inst.TargetType is checked.
	CheckAdoptionRuntime func(inst config.V1RuntimeBrokerInstanceConfig) error
	// Now is the clock.
	Now func() time.Time
}

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// ApplyInput is what apply converts.
type ApplyInput struct {
	// Plan is the plan built by BuildLocal and CollectHub, the same
	// builder and inputs as --plan.
	Plan *Plan
	// Choices are the reviewed choices the plan was built with.
	Choices []config.ConversionChoice
	// LegacyDefaultProfile is the legacy settings' default profile, for a
	// project with no active profile.
	LegacyDefaultProfile string
	// HostMode and HostModeSource are recorded in a new run's journal: the
	// host mode ("colocated" or "remote") and how it was known ("detected"
	// or "asserted"). Empty leaves the journal fields empty.
	HostMode       string
	HostModeSource string
	// LocalPlan marks a plan built without the Hub sections, for the
	// stopped phase of a co-located apply only: this host's server, which
	// is the Hub, is stopped. Every other path refuses it.
	LocalPlan bool
	// Drain suspends running agents bound to the legacy Runtime Broker before
	// adoption and records them in Journal.WakeList to be resumed once the
	// flat Runtime Broker instance is online.
	Drain bool
	// Force overrides never-suspend policies when Drain is true (requires
	// human principal authorization on the Hub). Refused when Drain is false.
	Force bool
	// CallerAgentRefs are optional identifiers (ID, name, slug) of the agent
	// process invoking convert, used to refuse self-draining an executor agent
	// running on the legacy Runtime Broker.
	CallerAgentRefs []string
}

// run is one locked operation: the env, the journal and its report.
type run struct {
	ctx                   context.Context
	env                   *Env
	j                     *Journal
	colocated             bool
	skippedOrphanProjects []string
}

func (r *run) save() *Refusal {
	if err := SaveJournal(r.env.GlobalDir, r.j, r.env.now()); err != nil {
		return refuse(RefuseLocalWrite)
	}
	return nil
}

// Apply converts the drained legacy host to the plan's instances (design
// sections 4.1 to 4.7, remote registration). It holds the
// host lock for its whole run. A refusal is returned in the report and as
// the error; the journal stays resumable.
func Apply(ctx context.Context, env *Env, in ApplyInput) (*Report, error) {
	lock, err := AcquireHostLock(env.GlobalDir)
	if err != nil {
		if errors.Is(err, ErrHostLockHeld) {
			return refused(ModeApply, nil, refuse(RefuseLockHeld))
		}
		return refused(ModeApply, nil, refuse(RefuseLocalWrite))
	}
	defer lock.Release()

	st, rep, err := startApply(env, in)
	if rep != nil {
		return rep, err
	}
	r := &run{ctx: ctx, env: env, j: st.j}
	legacyID := st.plan.LegacyBrokerID
	if in.Drain {
		drained, ref := r.drainRunningAgents(st, legacyID, in.Force)
		if ref != nil {
			return refused(ModeApply, r.j, ref)
		}
		if drained > 0 {
			// Draining running agents on a remote host requires the legacy
			// server to be up. Once drained, if the server is still running,
			// stop cleanly so the operator can stop it and re-run --apply.
			if stopRef := r.checkLegacyStopped(legacyID); stopRef != nil {
				if stopRef.Code == RefuseServerRunning {
					rep := reportFrom(ModeApply, r.j)
					rep.Notes = append(rep.Notes, NoteEvidenceKept, NoteRemoteDrainedAwaitingStop)
					return rep, nil
				}
				return refused(ModeApply, r.j, stopRef)
			}
		}
	}
	// P-3 and P-4: refuse active/blocking agents; collect adoptable suspended
	// agents and skipped terminal-phase agents.
	collected, ref := r.drainedAndStoppedCollect(legacyID)
	if ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.reconcileWakeListAfterCollect(collected.adoptable); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	projects, ref := r.applyPrechecks(st)
	if ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.applyPrecheckAdoption(st, collected.adoptable); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.applyBegin(st); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.recordAdoptedAgents(st, collected.adoptable); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.recordSkippedAgents(collected.skipped); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.applyRegister(st); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.populateAdoptedTargets(st); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	// Journaled in-place adoption of suspended agents (while legacy broker is
	// stopped, after registration + capacity carry-over, before settings switch).
	if ref := r.applyAdoptLocal(st); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	if ref := r.applyAdoptHub(); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	// Step 2: the settings.
	if ref := r.writeSettings(st.insts); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	// Strict post-adoption drained re-check before step 3 (section 4.6):
	// refuse any remaining non-terminal agent on legacyID, including suspended.
	if ref := r.drainedAndStoppedStrict(legacyID); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	// Step 3: re-point projects.
	if ref := r.repointProjects(st.plan, in.LegacyDefaultProfile, projects); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	// Strict post-adoption drained re-check before the switch instruction.
	if ref := r.drainedAndStoppedStrict(legacyID); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	return r.applyFinish()
}

// startLocalApply starts the stopped phase of a co-located apply from a
// plan built without the Hub sections: this host's server, which is the
// Hub, is stopped. It only resumes the run that stopped at awaiting-stop,
// and the plan digest (instances, env keys, profile map, choices) binds
// it to that run's plan, whose Hub checks the running phase passed.
func startLocalApply(env *Env, in ApplyInput) (*applyState, *Report, error) {
	p := in.Plan
	if p == nil {
		rep, err := refused(ModeApply, nil, refuse(RefuseHubSections))
		return nil, rep, err
	}
	if p.ExitCode() != ExitClean {
		rep, err := refused(ModeApply, nil, refuse(RefusePlanNotClean))
		return nil, rep, err
	}
	insts := p.SettingsInstances()
	if len(insts) == 0 || len(insts) != len(p.Instances) {
		rep, err := refused(ModeApply, nil, refuse(RefusePlanNotClean))
		return nil, rep, err
	}
	j, err := LoadJournal(env.GlobalDir)
	if err != nil {
		rep, err := refused(ModeApply, nil, refuse(RefuseLocalWrite))
		return nil, rep, err
	}
	if j == nil || j.State != JournalAwaitingStop || j.Rollback != nil {
		rep, err := refused(ModeApply, j, refuse(RefuseColocatedJournal))
		return nil, rep, err
	}
	// Pass 2 runs with the co-located Hub stopped, so BuildLocal could not
	// read the legacy Runtime Broker's name from the Hub. Restore the
	// instance names that Pass 1 registered and journaled so PlanDigest and
	// the written server.broker.instances match Pass 1 (and so a
	// mid-conversion binary upgrade keeps Pass 1's names).
	p = clonePlanForLocalNames(p)
	ApplyJournalInstanceNames(p, j)
	insts = p.SettingsInstances()
	digest, err := PlanDigest(p, in.Choices)
	if err != nil {
		rep, err := refused(ModeApply, j, refuse(RefuseLocalWrite))
		return nil, rep, err
	}
	if j.PlanDigest != digest {
		rep, err := refused(ModeApply, j, refuse(RefusePlanChanged))
		return nil, rep, err
	}
	// P-2: not already flat, unless this run wrote the same instances.
	current, err := env.LoadInstances()
	if err != nil {
		rep, err := refused(ModeApply, j, refuse(RefuseSettingsWrite))
		return nil, rep, err
	}
	if len(current) > 0 && !config.InstancesEqual(current, insts) {
		rep, err := refused(ModeApply, j, refuse(RefuseAlreadyFlat))
		return nil, rep, err
	}
	return &applyState{plan: p, insts: insts, digest: digest, j: j, resuming: true,
		hostMode: in.HostMode, hostModeSource: in.HostModeSource}, nil, nil
}

// applyState is what the checks before any write establish for one apply.
type applyState struct {
	plan                 *Plan
	insts                []config.V1RuntimeBrokerInstanceConfig
	maxAgents            map[string]int64
	legacyDefaultProfile string
	digest               string
	// j is the journal of the run being resumed, nil for a new run.
	j        *Journal
	resuming bool
	// hostMode and hostModeSource go into a new run's journal.
	hostMode       string
	hostModeSource string
}

// startApply runs the checks that need neither a Hub write nor a lock of
// their own: P-1, the capacity targets, the plan digest, the journal's
// resume rule (section 5.2) and P-2. A non-nil report ends the apply: a
// refusal (also returned as the error) or the no-op of an applied plan.
func startApply(env *Env, in ApplyInput) (*applyState, *Report, error) {
	if in.Force && !in.Drain {
		rep, err := refused(ModeApply, nil, refuse(RefuseForceWithoutDrain))
		return nil, rep, err
	}
	p := in.Plan
	// P-1: a clean plan for at least one instance, from the Hub too. A local
	// plan is taken only by the co-located stopped phase (startLocalApply).
	if in.LocalPlan || p == nil || p.LegacyBrokerID == "" || p.Agents == nil || p.Projects == nil {
		rep, err := refused(ModeApply, nil, refuse(RefuseHubSections))
		return nil, rep, err
	}
	if p.ExitCode() != ExitClean || p.Agents.Note != "" || p.Projects.Note != "" {
		rep, err := refused(ModeApply, nil, refuse(RefusePlanNotClean))
		return nil, rep, err
	}
	insts := p.SettingsInstances()
	if len(insts) == 0 || len(insts) != len(p.Instances) {
		rep, err := refused(ModeApply, nil, refuse(RefusePlanNotClean))
		return nil, rep, err
	}
	// The capacity carry-over (erratum E2 to sections 4.2 and 7): each new
	// row takes its planned explicit override (its share of L for
	// preserve_by_split, or 0 for no_limit); never unset.
	maxAgents, ref := capacityTargets(p, insts)
	if ref != nil {
		rep, err := refused(ModeApply, nil, ref)
		return nil, rep, err
	}
	digest, err := PlanDigest(p, in.Choices)
	if err != nil {
		rep, err := refused(ModeApply, nil, refuse(RefuseLocalWrite))
		return nil, rep, err
	}

	// The journal: resume only on an equal digest (section 5.2).
	j, err := LoadJournal(env.GlobalDir)
	if err != nil {
		rep, err := refused(ModeApply, nil, refuse(RefuseLocalWrite))
		return nil, rep, err
	}
	resuming := false
	if j != nil {
		switch j.State {
		case JournalRolledBack:
			j = nil // a finished rollback: a new run
		case JournalRollingBack:
			rep, err := refused(ModeApply, j, refuse(RefuseRollingBack))
			return nil, rep, err
		default:
			if j.LegacyBrokerID != p.LegacyBrokerID {
				rep, err := refused(ModeApply, j, refuse(RefuseOtherLegacy))
				return nil, rep, err
			}
			if j.PlanDigest != digest {
				rep, err := refused(ModeApply, j, refuse(RefusePlanChanged))
				return nil, rep, err
			}
			resuming = true
		}
	}

	// P-2: not already flat, unless this apply wrote the settings.
	current, err := env.LoadInstances()
	if err != nil {
		rep, err := refused(ModeApply, j, refuse(RefuseSettingsWrite))
		return nil, rep, err
	}
	if len(current) > 0 && (!resuming || j.Settings.State == StepPending || !config.InstancesEqual(current, insts)) {
		rep, err := refused(ModeApply, j, refuse(RefuseAlreadyFlat))
		return nil, rep, err
	}
	if resuming && j.State == JournalApplied {
		rep := reportFrom(ModeApply, j)
		rep.Notes = append(rep.Notes, NoteNoop)
		return nil, rep, nil
	}
	return &applyState{plan: p, insts: insts, maxAgents: maxAgents, legacyDefaultProfile: in.LegacyDefaultProfile,
		digest: digest, j: j, resuming: resuming,
		hostMode: in.HostMode, hostModeSource: in.HostModeSource}, nil, nil
}

// applyPrechecks runs P-5 (the capacity permission), P-6 (names), P-7
// (no local path link, except the system Global project on a co-located
// conversion) and the project default resolution check, and returns the
// per-project facts for step 3.
func (r *run) applyPrechecks(st *applyState) ([]projectFacts, *Refusal) {
	legacyID := st.plan.LegacyBrokerID
	// P-5: the capacity write needs quota.update (hub-scoped), read from
	// the legacy row's settings capabilities before anything is written.
	if ref := r.checkCapacityPermission(legacyID); ref != nil {
		return nil, ref
	}
	// P-6: no name collision, other than a row this run registered.
	if ref := r.checkNames(st.insts); ref != nil {
		return nil, ref
	}
	// P-7 and the per-project facts for step 3.
	projects, ref := r.collectProjects(legacyID)
	if ref != nil {
		return nil, ref
	}
	if ref := r.checkProjectDefaults(st, projects); ref != nil {
		return nil, ref
	}
	return projects, nil
}

// applyBegin creates the journal of a new run and keeps the evidence copy
// and the copy of the instances step 2 writes.
func (r *run) applyBegin(st *applyState) *Refusal {
	if r.j == nil {
		j, err := NewJournal(st.digest, st.plan.LegacyBrokerID, r.env.now())
		if err != nil {
			return refuse(RefuseLocalWrite)
		}
		r.j = j
		r.j.HostMode, r.j.HostModeSource = st.hostMode, st.hostModeSource
		if st.plan != nil && st.plan.Agents != nil {
			planned := len(st.plan.Agents.Adoptable)
			r.j.PlannedAdoptable = &planned
		}
		for _, inst := range st.insts {
			target, ok := st.maxAgents[inst.Key]
			if !ok {
				return refuse(RefuseCapacityUnknown)
			}
			v := target
			r.j.Register = append(r.j.Register, RegisterItem{Key: inst.Key, Name: inst.Name, ItemStatus: ItemStatus{State: StepPending},
				MaxAgents: &v, Capacity: ItemStatus{State: StepPending}})
		}
	}
	if len(r.skippedOrphanProjects) > 0 {
		seen := make(map[string]bool, len(r.j.SkippedOrphanProjectIDs)+len(r.skippedOrphanProjects))
		for _, id := range r.j.SkippedOrphanProjectIDs {
			seen[id] = true
		}
		for _, id := range r.skippedOrphanProjects {
			if !seen[id] {
				seen[id] = true
				r.j.SkippedOrphanProjectIDs = append(r.j.SkippedOrphanProjectIDs, id)
			}
		}
		sort.Strings(r.j.SkippedOrphanProjectIDs)
	}
	// The evidence copy and the copy of the instances step 2 writes.
	return r.keepCopies(st.insts)
}

// applyRegister runs step 1 (registration, the first Hub write, behind the
// Hub's experiment gate and name check) and step 1b (each instance row's
// agent limit, written and read back before step 3, so the row never
// serves agents without it).
func (r *run) applyRegister(st *applyState) *Refusal {
	for i := range r.j.Register {
		if ref := r.register(&r.j.Register[i], st.insts); ref != nil {
			return ref
		}
	}
	for i := range r.j.Register {
		if ref := r.carryCapacity(&r.j.Register[i]); ref != nil {
			return ref
		}
	}
	return nil
}

// applyFinish marks the switch done and the run applied.
func (r *run) applyFinish() (*Report, error) {
	r.j.Switch = ItemStatus{State: StepDone}
	r.j.State = JournalApplied
	if ref := r.save(); ref != nil {
		return refused(ModeApply, r.j, ref)
	}
	rep := reportFrom(ModeApply, r.j)
	switchNote := NoteSwitch
	if len(wakeListPending(r.j)) > 0 {
		switchNote = NoteSwitchWithWake
	}
	rep.Notes = append(rep.Notes, NoteEvidenceKept, NoteLegacyLinks, switchNote)
	return rep, nil
}

// refused returns the report of a refusal and the refusal as the error.
func refused(mode string, j *Journal, ref *Refusal) (*Report, error) {
	rep := reportFrom(mode, j)
	rep.Refusal = ref
	return rep, ref
}

// drainedResult holds the adoptable (suspended) and skipped (terminal-phase)
// agents found on a Runtime Broker by drainedCollect.
type drainedResult struct {
	adoptable []AgentEntry
	skipped   []AgentEntry
}

// drainedAndStoppedStrict is the post-adoption P-3/P-4 check: the server is
// not running, the legacy row is not online with a recent heartbeat, and NO
// non-terminal agent (including suspended) remains bound to legacyID.
func (r *run) drainedAndStoppedStrict(legacyID string) *Refusal {
	if ref := r.checkLegacyStopped(legacyID); ref != nil {
		return ref
	}
	return r.drainedStrict(legacyID, RefuseNotDrained)
}

// drainedAndStoppedCollect runs P-4 and P-3, returning adoptable suspended
// agents and skipped terminal-phase agents bound to legacyID.
func (r *run) drainedAndStoppedCollect(legacyID string) (drainedResult, *Refusal) {
	if ref := r.checkLegacyStopped(legacyID); ref != nil {
		return drainedResult{}, ref
	}
	return r.drainedCollect(legacyID, RefuseNotDrained)
}

// checkLegacyStopped is P-4: the server is not running and the legacy row is
// not online with a recent heartbeat.
func (r *run) checkLegacyStopped(legacyID string) *Refusal {
	if r.env.ServerRunning != nil && r.env.ServerRunning(r.ctx) {
		return refuse(RefuseServerRunning)
	}
	row, err := r.env.Client.RuntimeBrokers().Get(r.ctx, legacyID)
	if err == nil && row == nil {
		err = errEmptyResponse
	}
	if err != nil {
		return refuseHub(RefuseHubRequest, err)
	}
	if strings.EqualFold(row.Status, "online") && r.env.now().Sub(row.LastHeartbeat) < recentHeartbeat {
		return refuse(RefuseServerRunning)
	}
	return nil
}

// drained refuses with code when an active/blocking agent is bound to brokerID
// (pre-adoption: suspended agents are tolerated).
func (r *run) drained(brokerID, code string) *Refusal {
	_, ref := r.drainedCheck(brokerID, code, true)
	return ref
}

// drainedStrict refuses with code when ANY non-terminal agent — including
// suspended agents — remains bound to brokerID after adoption.
func (r *run) drainedStrict(brokerID, code string) *Refusal {
	_, ref := r.drainedCheck(brokerID, code, false)
	return ref
}

// drainedCollect refuses with code when an active/blocking agent is bound to
// brokerID, and returns adoptable suspended agents and skipped terminal agents
// bound to brokerID.
func (r *run) drainedCollect(brokerID, code string) (drainedResult, *Refusal) {
	return r.drainedCheck(brokerID, code, true)
}

func (r *run) drainedCheck(brokerID, code string, allowSuspended bool) (drainedResult, *Refusal) {
	opts := &hubclient.ListAgentsOptions{RuntimeBrokerID: brokerID}
	var blocking []AgentEntry
	var res drainedResult
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page == maxAgentPages {
			return drainedResult{}, refuse(RefuseHubRequest)
		}
		resp, err := r.env.Client.Agents().List(r.ctx, opts)
		if err == nil && resp == nil {
			err = errEmptyResponse
		}
		if err != nil {
			return drainedResult{}, refuseHub(RefuseHubRequest, err)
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
				res.skipped = append(res.skipped, entry)
			case allowSuspended && isAdoptablePhase(a.Phase):
				res.adoptable = append(res.adoptable, entry)
			default:
				blocking = append(blocking, entry)
			}
		}
		if resp.Page.NextCursor == "" || resp.Page.NextCursor == opts.Page.Cursor {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}
	sortAgentEntries := func(items []AgentEntry) {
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
	sortAgentEntries(blocking)
	sortAgentEntries(res.adoptable)
	sortAgentEntries(res.skipped)
	if len(blocking) > 0 {
		ref := refuse(code)
		ref.Agents = blocking
		return drainedResult{}, ref
	}
	return res, nil
}

// checkNames is P-6: no existing row has a planned instance's name or
// slug, other than the row this run already registered for that key.
func (r *run) checkNames(insts []config.V1RuntimeBrokerInstanceConfig) *Refusal {
	own := map[string]bool{}
	if r.j != nil {
		for _, it := range r.j.Register {
			if it.BrokerID != "" {
				own[it.BrokerID] = true
				continue
			}
			if it.State != StepPending {
				if id, ok, err := identityBrokerID(r.env.GlobalDir, it.Key); err == nil && ok {
					own[id] = true
				}
			}
		}
	}
	var conflicts []string
	for _, inst := range insts {
		resp, err := r.env.Client.RuntimeBrokers().List(r.ctx, &hubclient.ListBrokersOptions{Name: inst.Name})
		if err == nil && resp == nil {
			err = errEmptyResponse
		}
		if err != nil {
			return refuseHub(RefuseHubRequest, err)
		}
		for _, b := range resp.Brokers {
			if own[b.ID] {
				continue
			}
			// The list is filtered by name only (the API has no slug
			// filter), so a slug collision on a row of another name is not
			// seen here: the Hub refuses it at registration (R2), in step 1,
			// before the settings change.
			if strings.EqualFold(b.Name, inst.Name) {
				conflicts = append(conflicts, inst.Key)
				break
			}
		}
	}
	if len(conflicts) > 0 {
		ref := refuse(RefuseNameConflict)
		ref.Keys = conflicts
		return ref
	}
	return nil
}

// projectFacts are the Hub facts step 3 needs for one project.
type projectFacts struct {
	id            string
	defaultID     string
	activeProfile string
	providers     map[string]bool
}

// collectProjects is P-7 plus the facts for step 3: every project the
// legacy row provides, its providers, its default and its active profile.
// On a co-located conversion (r.colocated), a local_path link on the built-in
// system Global project is not refused: step 3 links the new flat instance(s)
// without a local_path while leaving the offline legacy link intact for rollback.
func (r *run) collectProjects(legacyID string) ([]projectFacts, *Refusal) {
	c := r.env.Client
	resp, err := c.RuntimeBrokers().ListProjects(r.ctx, legacyID)
	if err == nil && resp == nil {
		err = errEmptyResponse
	}
	if err != nil {
		return nil, refuseHub(RefuseHubRequest, err)
	}
	var out []projectFacts
	var pathLinked []string
	var skippedOrphans []string
	for _, info := range resp.Projects {
		f := projectFacts{id: info.ProjectID, providers: map[string]bool{}}
		// Only treat HTTP 404 as an orphaned project_contributors row on
		// ListProviders (which returns 403 on authorization denial and 404
		// only when the project row does not exist). Once ListProviders
		// confirms the project exists, any error on subsequent reads refuses.
		provs, err := c.Projects().ListProviders(r.ctx, info.ProjectID)
		if err == nil && provs == nil {
			err = errEmptyResponse
		}
		if err != nil {
			if apiclient.IsNotFoundError(err) {
				skippedOrphans = append(skippedOrphans, info.ProjectID)
				continue
			}
			return nil, refuseHub(RefuseHubRequest, err)
		}
		hasLocalPath := false
		for _, pv := range provs.Providers {
			f.providers[pv.BrokerID] = true
			if pv.BrokerID == legacyID && pv.LocalPath != "" {
				hasLocalPath = true
			}
		}
		proj, err := c.Projects().Get(r.ctx, info.ProjectID)
		if err == nil && proj == nil {
			err = errEmptyResponse
		}
		if err != nil {
			return nil, refuseHub(RefuseHubRequest, err)
		}
		if hasLocalPath && (!r.colocated || !isSystemGlobalProject(proj)) {
			pathLinked = append(pathLinked, info.ProjectID)
		}
		f.defaultID = proj.DefaultRuntimeBrokerID
		if _, err := c.Projects().GetSettings(r.ctx, info.ProjectID); err != nil {
			return nil, refuseHub(RefuseHubRequest, err)
		}
		out = append(out, f)
	}
	sort.Strings(skippedOrphans)
	r.skippedOrphanProjects = skippedOrphans
	if len(pathLinked) > 0 {
		sort.Strings(pathLinked)
		ref := refuse(RefuseLocalPath)
		ref.Projects = pathLinked
		return nil, ref
	}
	sort.Slice(out, func(i, k int) bool { return out[i].id < out[k].id })
	return out, nil
}

// keepCopies writes the evidence copy of the pre-apply settings and the
// copy of the instances step 2 writes, once per run.
func (r *run) keepCopies(insts []config.V1RuntimeBrokerInstanceConfig) *Refusal {
	if r.j.EvidenceFile == "" {
		data, err := r.env.ReadSettings()
		if err != nil {
			return refuse(RefuseLocalWrite)
		}
		if r.j.EvidenceFile, err = WriteEvidenceCopy(r.env.GlobalDir, r.j.RunID, data); err != nil {
			return refuse(RefuseLocalWrite)
		}
	}
	if r.j.InstancesFile == "" {
		data, err := yamlv3.Marshal(insts)
		if err != nil {
			return refuse(RefuseLocalWrite)
		}
		if r.j.InstancesFile, err = WriteInstancesCopy(r.env.GlobalDir, r.j.RunID, data); err != nil {
			return refuse(RefuseLocalWrite)
		}
	}
	return r.save()
}

// register is step 1 for one instance: started, the registration, done.
// A re-run re-registers by the saved identity (idempotent).
func (r *run) register(it *RegisterItem, insts []config.V1RuntimeBrokerInstanceConfig) *Refusal {
	if it.State == StepDone {
		return nil
	}
	var inst *config.V1RuntimeBrokerInstanceConfig
	for i := range insts {
		if insts[i].Key == it.Key {
			inst = &insts[i]
		}
	}
	if inst == nil {
		return refuse(RefusePlanChanged)
	}
	it.ItemStatus = ItemStatus{State: StepStarted}
	if ref := r.save(); ref != nil {
		return ref
	}
	brokerID, targetID, err := r.env.Register(r.ctx, *inst)
	if err != nil {
		ref := refuseHub(RefuseRegister, err)
		it.Error = fixedError(ref)
		// The Hub may hold a row for this instance already (registered, then
		// join, an acknowledgement or the credential save failed): record
		// the ID the identity file carries, so rollback deregisters it.
		if id, ok, ierr := identityBrokerID(r.env.GlobalDir, it.Key); ierr == nil && ok {
			it.BrokerID = id
		}
		if sref := r.save(); sref != nil {
			return sref
		}
		return ref
	}
	it.BrokerID, it.RuntimeTargetID = brokerID, targetID
	it.ItemStatus = ItemStatus{State: StepDone}
	return r.save()
}

// writeSettings is step 2: server.broker.instances, verbatim.
func (r *run) writeSettings(insts []config.V1RuntimeBrokerInstanceConfig) *Refusal {
	if r.j.Settings.State == StepDone {
		return nil
	}
	// The instances copy is what rollback compares the settings against,
	// so it must equal what this step writes: a resume may carry a changed
	// list (a rotated env value leaves the plan digest equal).
	if r.j.InstancesFile != "" {
		data, err := yamlv3.Marshal(insts)
		if err != nil {
			return refuse(RefuseLocalWrite)
		}
		if err := ReplaceInstancesCopy(r.env.GlobalDir, r.j.InstancesFile, data); err != nil {
			return refuse(RefuseLocalWrite)
		}
	}
	r.j.Settings = ItemStatus{State: StepStarted}
	if ref := r.save(); ref != nil {
		return ref
	}
	if err := r.env.WriteInstances(insts); err != nil {
		ref := refuse(RefuseSettingsWrite)
		var mm *config.InstancesMismatchError
		if errors.As(err, &mm) {
			ref.Keys = mm.Keys
		}
		r.j.Settings.Error = fixedError(ref)
		if sref := r.save(); sref != nil {
			return sref
		}
		return ref
	}
	r.j.Settings = ItemStatus{State: StepDone}
	return r.save()
}

// instanceFor maps a profile to its planned instance key.
func instanceFor(p *Plan, profile string) string {
	if profile == "" {
		return ""
	}
	for _, m := range p.ProfileMap {
		if m.Profile == profile {
			return m.Instance
		}
	}
	return ""
}

// resolveDefaultKey chooses the planned instance key that takes over a
// project's legacy default Runtime Broker: the instance of the project's
// active profile, else of the legacy default profile, else the sole planned
// instance when there is only one.
func resolveDefaultKey(p *Plan, insts []config.V1RuntimeBrokerInstanceConfig, activeProfile, legacyDefaultProfile string) string {
	planned := make(map[string]bool, len(insts))
	for _, inst := range insts {
		planned[inst.Key] = true
	}
	if key := instanceFor(p, activeProfile); planned[key] {
		return key
	}
	if key := instanceFor(p, legacyDefaultProfile); planned[key] {
		return key
	}
	if len(insts) == 1 {
		return insts[0].Key
	}
	return ""
}

// checkProjectDefaults verifies up front (before any Hub or local write)
// that every project whose default Runtime Broker points at the legacy row
// resolves to a planned instance.
func (r *run) checkProjectDefaults(st *applyState, projects []projectFacts) *Refusal {
	legacyID := st.plan.LegacyBrokerID
	ownBrokers := map[string]bool{}
	prior := map[string]ProjectItem{}
	if r.j != nil {
		for _, reg := range r.j.Register {
			if reg.BrokerID != "" {
				ownBrokers[reg.BrokerID] = true
			}
		}
		for _, it := range r.j.Projects {
			prior[it.ProjectID] = it
		}
	}
	var ambiguous []string
	for _, f := range projects {
		if prev, ok := prior[f.id]; ok && prev.State == StepDone {
			continue
		}
		needsDefault := f.defaultID == legacyID
		if prev, ok := prior[f.id]; ok && prev.OldDefault == legacyID && ownBrokers[f.defaultID] {
			needsDefault = true
		}
		if !needsDefault {
			continue
		}
		if resolveDefaultKey(st.plan, st.insts, f.activeProfile, st.legacyDefaultProfile) == "" {
			ambiguous = append(ambiguous, f.id)
		}
	}
	if len(ambiguous) > 0 {
		ref := refuse(RefuseDefaultUnknown)
		ref.Projects = ambiguous
		return ref
	}
	return nil
}

// repointProjects is step 3: each project gets a provider link to every
// mapped instance, and a default that pointed at the legacy row is set
// to the instance of the project's active profile (or of the legacy
// default profile). The legacy link is kept.
func (r *run) repointProjects(p *Plan, legacyDefaultProfile string, projects []projectFacts) *Refusal {
	brokerByKey := map[string]string{}
	ownBrokers := map[string]bool{}
	for _, it := range r.j.Register {
		brokerByKey[it.Key] = it.BrokerID
		if it.BrokerID != "" {
			ownBrokers[it.BrokerID] = true
		}
	}
	var linkAll []string
	seen := map[string]bool{}
	for _, m := range p.ProfileMap {
		if m.Instance == "" {
			continue
		}
		id := brokerByKey[m.Instance]
		if id == "" {
			return refuse(RefuseHubRequest)
		}
		if !seen[id] {
			seen[id] = true
			linkAll = append(linkAll, id)
		}
	}
	sort.Strings(linkAll)

	items := map[string]*ProjectItem{}
	for i := range r.j.Projects {
		items[r.j.Projects[i].ProjectID] = &r.j.Projects[i]
	}
	c := r.env.Client.Projects()
	for _, f := range projects {
		it := items[f.id]
		if it == nil {
			r.j.Projects = append(r.j.Projects, ProjectItem{ProjectID: f.id, OldDefault: f.defaultID, Linked: []string{}, ItemStatus: ItemStatus{State: StepPending}})
			// The append may move the slice; rebuild the index.
			items = map[string]*ProjectItem{}
			for i := range r.j.Projects {
				items[r.j.Projects[i].ProjectID] = &r.j.Projects[i]
			}
			it = items[f.id]
		}
		if it.State == StepDone {
			continue
		}
		needsDefault := f.defaultID == r.j.LegacyBrokerID ||
			(it.NewDefault != "" && f.defaultID == it.NewDefault) ||
			(it.OldDefault == r.j.LegacyBrokerID && ownBrokers[f.defaultID])
		newDefault := ""
		if needsDefault {
			key := instanceFor(p, f.activeProfile)
			if brokerByKey[key] == "" {
				key = instanceFor(p, legacyDefaultProfile)
			}
			if brokerByKey[key] == "" && len(r.j.Register) == 1 {
				key = r.j.Register[0].Key
			}
			if newDefault = brokerByKey[key]; newDefault == "" {
				ref := refuse(RefuseDefaultUnknown)
				ref.Projects = []string{f.id}
				return ref
			}
		}
		it.ItemStatus = ItemStatus{State: StepStarted}
		if ref := r.save(); ref != nil {
			return ref
		}
		for _, id := range linkAll {
			if !f.providers[id] {
				if _, err := c.AddProvider(r.ctx, f.id, &hubclient.AddProviderRequest{BrokerID: id}); err != nil {
					return r.failProject(it, refuseHub(RefuseHubRequest, err))
				}
			}
			if !contains(it.Linked, id) {
				it.Linked = append(it.Linked, id)
			}
		}
		if newDefault != "" && f.defaultID != newDefault {
			if _, err := c.Update(r.ctx, f.id, &hubclient.UpdateProjectRequest{DefaultRuntimeBrokerID: newDefault}); err != nil {
				return r.failProject(it, refuseHub(RefuseHubRequest, err))
			}
		}
		if newDefault != "" {
			it.NewDefault = newDefault
		}
		// Read-back.
		provs, err := c.ListProviders(r.ctx, f.id)
		if err == nil && provs == nil {
			err = errEmptyResponse
		}
		if err != nil {
			return r.failProject(it, refuseHub(RefuseHubRequest, err))
		}
		have := map[string]bool{}
		for _, pv := range provs.Providers {
			have[pv.BrokerID] = true
		}
		for _, id := range linkAll {
			if !have[id] {
				return r.failProject(it, refuse(RefuseHubRequest))
			}
		}
		if newDefault != "" {
			proj, err := c.Get(r.ctx, f.id)
			if err == nil && proj == nil {
				err = errEmptyResponse
			}
			if err != nil {
				return r.failProject(it, refuseHub(RefuseHubRequest, err))
			}
			if proj.DefaultRuntimeBrokerID != newDefault {
				return r.failProject(it, refuse(RefuseHubRequest))
			}
		}
		it.ItemStatus = ItemStatus{State: StepDone}
		if ref := r.save(); ref != nil {
			return ref
		}
	}
	return nil
}

func (r *run) failProject(it *ProjectItem, ref *Refusal) *Refusal {
	it.Error = fixedError(ref)
	ref.Projects = []string{it.ProjectID}
	if sref := r.save(); sref != nil {
		return sref
	}
	return ref
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// capacityTargets maps each planned instance key to the explicit agent limit
// its Hub row takes over: 0 (unlimited) for no_limit, or its positive share
// of the legacy row's explicit override for preserve_by_split.
func capacityTargets(p *Plan, insts []config.V1RuntimeBrokerInstanceConfig) (map[string]int64, *Refusal) {
	c := p.Capacity
	if c.Status != CapacityPlanned {
		return nil, refuse(RefuseCapacityUnknown)
	}
	planned := make(map[string]bool, len(insts))
	for _, inst := range insts {
		if inst.Key == "" || planned[inst.Key] {
			return nil, refuse(RefusePlanNotClean)
		}
		planned[inst.Key] = true
	}
	switch c.Outcome {
	case capacityplan.OutcomeNoLimit:
		targets := make(map[string]int64, len(insts))
		for _, inst := range insts {
			targets[inst.Key] = 0
		}
		return targets, nil
	case capacityplan.OutcomePreserveBySplit:
		if c.MaxAgents == nil || *c.MaxAgents <= 0 || len(c.Allocations) != len(insts) {
			return nil, refuse(RefuseCapacitySplit)
		}
		targets := make(map[string]int64, len(insts))
		var sum int64
		for _, a := range c.Allocations {
			if !planned[a.Instance] || a.MaxAgents <= 0 {
				return nil, refuse(RefuseCapacitySplit)
			}
			if _, dup := targets[a.Instance]; dup {
				return nil, refuse(RefuseCapacitySplit)
			}
			if a.MaxAgents > *c.MaxAgents-sum {
				return nil, refuse(RefuseCapacitySplit)
			}
			sum += a.MaxAgents
			targets[a.Instance] = a.MaxAgents
		}
		return targets, nil
	case capacityplan.OutcomeOperatorDecisionRequired:
		return nil, refuse(RefuseCapacityDecision)
	}
	return nil, refuse(RefuseCapacityUnknown)
}

func (r *run) settingsAPI() (hubclient.RuntimeBrokerSettingsGetter, hubclient.RuntimeBrokerSettingsPutter, bool) {
	brokers := r.env.Client.RuntimeBrokers()
	g, ok1 := brokers.(hubclient.RuntimeBrokerSettingsGetter)
	p, ok2 := brokers.(hubclient.RuntimeBrokerSettingsPutter)
	return g, p, ok1 && ok2
}

// checkCapacityPermission is the up-front check of the capacity write's
// permission: the legacy row's settings capabilities (hub-scoped, so they
// hold for the new row too).
func (r *run) checkCapacityPermission(legacyID string) *Refusal {
	g, _, ok := r.settingsAPI()
	if !ok {
		return refuse(RefuseCapacityUnknown)
	}
	s, err := g.GetSettings(r.ctx, legacyID)
	if err == nil && s == nil {
		err = errEmptyResponse
	}
	if err != nil {
		return refuseHub(RefuseHubRequest, err)
	}
	if !s.Capabilities.Update {
		return refuse(RefuseCapacityPermission)
	}
	return nil
}

// carryCapacity is the capacity item of one instance. Its drift rule is
// decided by the journal: before the item is done an unset value is
// written and an equal value is taken as done; once it is done the value
// must still be the target. Any other value refuses, naming the key.
func (r *run) carryCapacity(it *RegisterItem) *Refusal {
	if it.MaxAgents == nil || it.BrokerID == "" {
		return refuse(RefuseCapacityUnknown)
	}
	target := *it.MaxAgents
	g, put, ok := r.settingsAPI()
	if !ok {
		return refuse(RefuseCapacityUnknown)
	}
	drift := func() *Refusal {
		ref := refuse(RefuseCapacityDrift)
		ref.Keys = []string{it.Key}
		return ref
	}
	read := func() (*hubclient.RuntimeBrokerSettings, *Refusal) {
		s, err := g.GetSettings(r.ctx, it.BrokerID)
		if err == nil && s == nil {
			err = errEmptyResponse
		}
		if err != nil {
			return nil, refuseHub(RefuseHubRequest, err)
		}
		return s, nil
	}
	cur, ref := read()
	if ref != nil {
		return r.failCapacity(it, ref)
	}
	if it.Capacity.State == StepDone {
		if cur.Settings.MaxAgents == nil || *cur.Settings.MaxAgents != target {
			return drift()
		}
		return nil
	}
	if cur.Settings.MaxAgents != nil {
		if *cur.Settings.MaxAgents != target {
			return r.failCapacity(it, drift())
		}
		it.Capacity = ItemStatus{State: StepDone}
		return r.save()
	}
	it.Capacity = ItemStatus{State: StepStarted}
	if ref := r.save(); ref != nil {
		return ref
	}
	// One write, and on a stale revision (409) one re-read: equal is done,
	// still unset is written once more with the fresh revision, anything
	// else refuses. Never a blind retry.
	rev := cur.Revision
	for attempt := 0; ; attempt++ {
		v := target
		_, err := put.PutMaxAgents(r.ctx, it.BrokerID, &v, rev)
		if err == nil {
			break
		}
		if apiclient.IsForbiddenError(err) {
			return r.failCapacity(it, refuseHub(RefuseCapacityPermission, err))
		}
		if !apiclient.IsConflictError(err) || attempt > 0 {
			return r.failCapacity(it, refuseHub(RefuseHubRequest, err))
		}
		again, ref := read()
		if ref != nil {
			return r.failCapacity(it, ref)
		}
		if again.Settings.MaxAgents != nil {
			if *again.Settings.MaxAgents != target {
				return r.failCapacity(it, drift())
			}
			break // someone wrote the same value
		}
		rev = again.Revision
	}
	back, ref := read()
	if ref != nil {
		return r.failCapacity(it, ref)
	}
	if back.Settings.MaxAgents == nil || *back.Settings.MaxAgents != target {
		return r.failCapacity(it, drift())
	}
	it.Capacity = ItemStatus{State: StepDone}
	return r.save()
}

func (r *run) failCapacity(it *RegisterItem, ref *Refusal) *Refusal {
	it.Capacity.Error = fixedError(ref)
	if sref := r.save(); sref != nil {
		return sref
	}
	return ref
}
