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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// The report of --apply, --status and --rollback. Like the plan, it holds
// keys, names, IDs, states and fixed texts only: no report type has a
// field that can carry a settings value, and Hub or OS error strings are
// never copied into it (sec R2).

// Report modes.
const (
	ModeApply    = "apply"
	ModeStatus   = "status"
	ModeRollback = "rollback"
	ModeWake     = "wake"
)

// Refusal codes. Each has a fixed text (RefusalText).
const (
	RefuseLockHeld           = "lock_held"
	RefusePlanNotClean       = "plan_not_clean"
	RefuseHubSections        = "hub_sections_missing"
	RefuseMultipleInstances  = "multiple_instances"
	RefuseCapacitySplit      = "capacity_split"
	RefuseCapacityUnknown    = "capacity_unknown"
	RefuseCapacityDecision   = "capacity_decision_required"
	RefuseCapacityPermission = "capacity_permission"
	RefuseCapacityDrift      = "capacity_changed"
	RefuseAlreadyFlat        = "already_flat"
	RefusePlanChanged        = "plan_changed"
	RefuseOtherLegacy        = "other_legacy_broker"
	RefuseRollingBack        = "rollback_in_progress"
	RefuseNotDrained         = "not_drained"
	RefuseServerRunning      = "server_running"
	RefuseNameConflict       = "name_conflict"
	RefuseLocalPath          = "local_path_link"
	RefuseHubRequest         = "hub_request_failed"
	RefuseRegister           = "register_failed"
	RefuseSettingsWrite      = "settings_write_failed"
	RefuseSettingsChanged    = "settings_changed_since_apply"
	RefuseLocalWrite         = "local_write_failed"
	RefuseNoJournal          = "no_journal"
	RefuseNothingToRollBack  = "nothing_to_roll_back"
	RefuseDefaultUnknown     = "default_instance_unknown"
	RefuseInstanceDrained    = "instance_not_drained"
	RefuseIdentityUnreadable = "identity_unreadable"

	// The co-located path (design section 4.8 and Q7).
	RefuseColocatedUnknown    = "colocated_mode_unknown"
	RefuseHostModeConflict    = "host_mode_conflict"
	RefuseColocatedServerDown = "colocated_server_down"
	RefuseColocatedJournal    = "colocated_journal_state"
	RefuseStoreReplica        = "store_replica_setup"
	RefuseStoreUnknown        = "store_topology_unknown"
	RefuseStoreUnreadable     = "store_unreadable"
	RefuseSingleHubMisplaced  = "single_hub_replica_misplaced"
	RefuseSingleHubRequired   = "single_hub_replica_required"
	RefuseHubEndpointAnswers  = "hub_endpoint_answers"
	RefuseHubEndpointUnprobed = "hub_endpoint_unprobeable"
	RefuseStopRecheckMissing  = "stop_recheck_missing"
	RefuseStopRecheckExpired  = "stop_recheck_expired"
	RefuseCredentialsCleanup  = "credentials_cleanup_failed"

	// In-place adoption of suspended agents (ptone/scion#11760).
	RefuseAdoptionUnsupported     = "adoption_unsupported"
	RefuseAdoptedContainerRunning = "adopted_container_running"
	RefuseAdoptedAgentResumed     = "adopted_agent_resumed"
	RefuseOwnershipSeed           = "ownership_seed_failed"
	RefuseContainerCleanup        = "container_cleanup_failed"

	// Pre-window drain and post-start wake (ptone/scion#11996).
	RefuseNeverSuspend        = "agent_never_suspend"
	RefuseForceSuspendDenied  = "force_suspend_forbidden"
	RefuseForceWithoutDrain   = "force_without_drain"
	RefuseWakeNotApplied      = "wake_not_applied"
	RefuseWakeInstanceOffline = "wake_instance_offline"
	RefuseWakeTargetInvalid   = "wake_target_invalid"
	RefuseWakeBindingMismatch = "wake_binding_mismatch"
	RefuseWakeFailed          = "wake_failed"

	// Co-located running agent refusal (ptone/scion#11991).
	RefuseColocatedRunningAgents = "colocated_running_agents"
)

var refusalTexts = map[string]string{
	RefuseLockHeld:           HeldByServerStartText,
	RefusePlanNotClean:       "the plan has blocking findings or needs an operator decision; review 'convert --plan' and resolve them first",
	RefuseHubSections:        "the plan needs this host's Runtime Broker row and the Hub sections; check the Hub login and the registration",
	RefuseMultipleInstances:  "this release applies a plan with exactly one instance; a plan with more instances is not applied yet",
	RefuseCapacitySplit:      "the plan's per-instance agent limits do not match the planned instances or exceed the legacy Runtime Broker's limit",
	RefuseCapacityDecision:   "the legacy Runtime Broker has no agent limit of its own (it inherits the Hub's), so the instance's limit needs an operator decision; set the legacy Runtime Broker's maxAgents first",
	RefuseCapacityPermission: "writing the instance's agent limit needs quota.update on the Hub; ask a Hub admin to run the apply, or to grant it",
	RefuseCapacityDrift:      "the instance's agent limit on the Hub is not the one apply carries over from the legacy Runtime Broker; it was changed since; set it back, or roll back",
	RefuseCapacityUnknown:    "the legacy Runtime Broker's agent limit could not be read from the Hub, so the instance's limit cannot be planned; check that its settings are visible to you",
	RefuseAlreadyFlat:        "server.broker.instances is already set and no apply of this plan is in progress; there is nothing to convert",
	RefusePlanChanged:        "the plan changed since apply started; finish or roll back first",
	RefuseOtherLegacy:        "the journal is for another legacy Runtime Broker ID; finish or roll back that run first",
	RefuseRollingBack:        "a rollback is in progress; finish it with 'convert --rollback' first",
	RefuseNotDrained:         "non-terminal agents are bound to the legacy Runtime Broker; finish or delete them, then run again",
	RefuseServerRunning:      "the server is running on this host (or the legacy Runtime Broker is online with a recent heartbeat); stop it with 'scion server stop', then run again",
	RefuseNameConflict:       "a Runtime Broker with a planned instance's name already exists on the Hub; rename the instance in the reviewed choices, then run again",
	RefuseLocalPath:          "a project links the legacy Runtime Broker through a local path, which a flat Runtime Broker cannot take over; relink it without a path first",
	RefuseHubRequest:         "a Hub request failed; nothing after it was done; run again to resume",
	RefuseRegister:           "registering the instance failed (for example, the Hub's flat Runtime Broker experiment is off, or a name conflict); settings are untouched; fix the cause and run again, or roll back",
	RefuseSettingsWrite:      "writing server.broker.instances failed; the settings file is unchanged; fix the cause and run again",
	RefuseSettingsChanged:    "server.broker.instances changed since apply wrote it; restore what apply wrote, or edit the settings file by hand",
	RefuseLocalWrite:         "a local convert file could not be written; fix the cause and run again",
	RefuseNoJournal:          "no convert run is recorded on this host",
	RefuseNothingToRollBack:  "the recorded convert run is already rolled back",
	RefuseDefaultUnknown:     "a project's default instance cannot be chosen from the plan",
	RefuseInstanceDrained:    "non-terminal agents are bound to a flat instance; finish or delete them, then run the rollback again",
	RefuseIdentityUnreadable: "an instance identity file could not be read; it must be an owner-only regular file holding valid JSON; fix it, then run the rollback again",

	RefuseColocatedUnknown:    "whether this host's server runs the Hub with an embedded Runtime Broker cannot be determined: no saved server or broker launch was found (or it, or the server settings, could not be read); either assert the mode with --host-mode colocated|remote, or start the server ('scion server start') or the Runtime Broker ('scion runtime-broker start') once through the daemon, then run the command again",
	RefuseHostModeConflict:    "the host mode is fixed by the first apply and is never overridden, and the sources disagree; run with the journaled mode, or roll back first",
	RefuseColocatedServerDown: "this step needs this host's Hub: start the server ('scion server start') and run the command again",
	RefuseColocatedJournal:    "the convert journal is in a state this command cannot continue from; see 'convert --status'",
	RefuseStoreReplica:        "this Hub's settings configure more than one Hub process for its store (an HA or replica setup), so another Hub could accept agents while this server is stopped; a co-located conversion is refused (--single-hub-replica does not override this)",
	RefuseStoreUnknown:        "whether more than one Hub process serves this Hub's store cannot be determined from its settings; a co-located conversion is refused",
	RefuseStoreUnreadable:     "the Hub's SQLite store could not be opened or read read-only; a co-located conversion is refused",
	RefuseSingleHubMisplaced:  "--single-hub-replica is accepted only on the stopped phase of a co-located '--apply' whose Hub uses an external database",
	RefuseSingleHubRequired:   "this Hub uses an external database, so this command cannot see whether another Hub process serves it; if exactly one Hub process serves it, say so with --single-hub-replica",
	RefuseHubEndpointAnswers:  "the Hub endpoint still answers with this server stopped, so another Hub process serves this store; a co-located conversion is refused",
	RefuseHubEndpointUnprobed: "the Hub endpoint could not be probed (none configured, or its address does not resolve); a co-located conversion is refused",
	RefuseStopRecheckMissing:  "the journal has no record of the drained re-check before the stop; start the server and run 'convert --apply' again to repeat the running phase",
	RefuseStopRecheckExpired:  "the server was stopped more than 30 minutes after the drained re-check; start the server and run 'convert --apply' again to repeat the running phase",
	RefuseCredentialsCleanup:  "an instance credentials file could not be removed; nothing past it was removed; fix the cause and run again",

	RefuseAdoptionUnsupported:     "in-place adoption of suspended agents is only supported on local container runtimes (docker, podman) without native suspend; drain or stop the suspended agents before converting",
	RefuseAdoptedContainerRunning: "an adopted suspended agent still has a running container on this host; stop it before running 'convert --apply' again",
	RefuseAdoptedAgentResumed:     "rollback refused: one or more adopted agents have already been resumed or started on the flat Runtime Broker instance",
	RefuseOwnershipSeed:           "seeding the flat Runtime Broker ownership record for an adopted agent failed; fix the cause and run again",
	RefuseContainerCleanup:        "removing an exited legacy container for an adopted agent failed; fix the cause and run again",

	RefuseNeverSuspend:        "one or more running agents are marked never-suspend; pass --force with --apply --drain to override (human principals only), or suspend them manually",
	RefuseForceSuspendDenied:  "cannot force-suspend a never-suspend agent: only human principals may override never-suspend",
	RefuseForceWithoutDrain:   "--force is accepted only with --apply --drain",
	RefuseWakeNotApplied:      "convert --wake requires an applied conversion run; finish 'convert --apply' first",
	RefuseWakeInstanceOffline: "one or more flat Runtime Broker instances have not reported online yet; start the server and run 'convert --wake' again once they show online in 'convert --status'",
	RefuseWakeTargetInvalid:   "one or more wake-list entries reference a flat Runtime Broker instance that is missing from the convert journal; refusing to wake",
	RefuseWakeBindingMismatch: "an agent in the wake list is no longer bound to the converted flat Runtime Broker instance or its recorded project; refusing to start it",
	RefuseWakeFailed:          "resuming one or more agents from the wake list failed; run 'convert --wake' (or 'convert --apply' on a co-located host) again to retry remaining agents",

	RefuseColocatedRunningAgents: "running agents are still bound to the legacy Runtime Broker; stop or suspend them (or use '--apply --drain' from outside this Hub's agents), or run colocated convert from outside this Hub's agents, then run again",
}

// RefusalText returns the fixed text for a refusal code.
func RefusalText(code string) string {
	if t, ok := refusalTexts[code]; ok {
		return t
	}
	return "the operation was refused"
}

// Fixed notes.
const (
	NoteEvidenceKept = "A copy of the settings file as it was before apply is kept in the convert directory, owner-only. It holds the full settings, including harness env values: do not share it."
	NoteSwitch       = "Apply is complete. Start the server ('scion server start'): it then hosts the flat instance(s) instead of the legacy Runtime Broker. Check with 'scion runtime-broker convert --status'."
	NoteNoop         = "Nothing to do: this plan is already applied."
	NoteRolledBack   = "Rollback is complete. The next 'scion server start' serves the legacy Runtime Broker again. The flat identity directories were moved aside, not deleted."
	NoteLegacyLinks  = "The legacy Runtime Broker stays linked to its projects (offline) until it is retired; nothing is re-created on a rollback."
	// NoteNoIdentity is followed by an instance key: its registration
	// started but recorded no Runtime Broker ID, and its identity file
	// holds none, so no row could be named for deregistration.
	NoteNoIdentity = "No Runtime Broker ID is recorded for an instance whose registration started, and its identity file holds none, so no row was deregistered for it. Check the Hub for a row of that name. Instance key:"

	// NoteColocatedAwaitingStop is the outage text of a co-located apply's
	// running phase. It is fixed, and a test holds it verbatim.
	NoteColocatedAwaitingStop = "The legacy Runtime Broker is drained and the flat instance is registered. " +
		"This host runs the Hub and its Runtime Broker in the same server process, so stopping the server takes the whole Hub down: " +
		"every user, Runtime Broker and agent connected to this Hub loses it until the server is started again. " +
		"Plan a maintenance window, then stop the server ('scion server stop') and run 'scion runtime-broker convert --apply' again."
	// NoteColocatedRollbackAwaitingStop is the outage text of a co-located
	// rollback's running phase.
	NoteColocatedRollbackAwaitingStop = "The flat instance row and its links are removed. " +
		"This host runs the Hub and its Runtime Broker in the same server process, so stopping the server takes the whole Hub down: " +
		"every user, Runtime Broker and agent connected to this Hub loses it until the server is started again. " +
		"Plan a maintenance window, then stop the server ('scion server stop') and run 'scion runtime-broker convert --rollback' again."

	NoteColocatedStart          = "The settings now name the flat instance. Start the server ('scion server start'): it serves the flat instance under its registered ID. Then run 'scion runtime-broker convert --apply' again to remove the unused instance credentials file."
	NoteColocatedStartWithWake  = "The settings now name the flat instance. Start the server ('scion server start'): it serves the flat instance under its registered ID. Then run 'scion runtime-broker convert --apply' again to remove the unused instance credentials file and resume the drained agents."
	NoteColocatedCleanupWaiting = "The flat instance has not reported online yet; its unused credentials file is kept until it does. Run 'scion runtime-broker convert --apply' again once it shows online in 'convert --status'."
	NoteColocatedDone           = "The conversion is complete: the flat instance serves this host and no unused instance credentials file remains."
	NoteColocatedRollbackStart  = "The flat instance is removed from the settings and its directory is moved aside, without its unused credentials file. Start the server ('scion server start'): it serves the legacy Runtime Broker again."

	NoteSwitchWithWake            = "Apply is complete. Start the server ('scion server start'): it then hosts the flat instance(s) instead of the legacy Runtime Broker. Once the flat instance(s) show online in 'scion runtime-broker convert --status', run 'scion runtime-broker convert --wake' to resume the drained agents."
	NoteRemoteDrainedAwaitingStop = "Running agents have been suspended and recorded in the wake list. Stop the server ('scion server stop') and run 'scion runtime-broker convert --apply' again to complete the conversion."
	NoteWakeDone                  = "All agents in the wake list have been resumed."
	NoteWakeEmpty                 = "No pending agents remain in the wake list."
)

// Refusal is a refused operation. It is an error whose text is fixed.
type Refusal struct {
	Code string `json:"code"`
	Text string `json:"text"`
	// HTTPStatus is the status of a failed Hub request, when there is one.
	HTTPStatus int `json:"httpStatus,omitempty"`
	// Agents are the non-terminal agents that block a drained check.
	Agents []AgentEntry `json:"agents,omitempty"`
	// Projects are project IDs a refusal names (a local path link).
	Projects []string `json:"projects,omitempty"`
	// Keys are instance keys a refusal names.
	Keys []string `json:"keys,omitempty"`
}

func (r *Refusal) Error() string {
	var b strings.Builder
	b.WriteString(r.Text)
	if r.HTTPStatus > 0 {
		fmt.Fprintf(&b, " (HTTP %d)", r.HTTPStatus)
	}
	if len(r.Keys) > 0 {
		fmt.Fprintf(&b, "; instance keys: %s", strings.Join(r.Keys, ", "))
	}
	if len(r.Projects) > 0 {
		fmt.Fprintf(&b, "; projects: %s", strings.Join(r.Projects, ", "))
	}
	for _, a := range r.Agents {
		fmt.Fprintf(&b, "; agent %s (%s) in project %s, phase %s",
			reportAgentDisplayName(a.Name, a.Slug, a.ID), a.ID, reportAgentProject(a.Project, a.ProjectID), a.Phase)
	}
	return b.String()
}

func refuse(code string) *Refusal { return &Refusal{Code: code, Text: RefusalText(code)} }

// refuseHub is a Hub request refusal carrying the HTTP status only.
func refuseHub(code string, err error) *Refusal {
	r := refuse(code)
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode > 0 {
		r.HTTPStatus = apiErr.StatusCode
	}
	return r
}

// fixedError is the journal's error text for a failure: the refusal's
// fixed text and, for a Hub request, its status.
func fixedError(r *Refusal) string {
	if r.HTTPStatus > 0 {
		return fmt.Sprintf("%s (HTTP %d)", r.Text, r.HTTPStatus)
	}
	return r.Text
}

// InstanceLine is one instance in a report.
type InstanceLine struct {
	Key             string    `json:"key"`
	Name            string    `json:"name"`
	BrokerID        string    `json:"brokerId,omitempty"`
	RuntimeTargetID string    `json:"runtimeTargetId,omitempty"`
	State           StepState `json:"state"`
	// Online is the Hub's view of the instance row (--status only).
	Online *bool `json:"online,omitempty"`
}

// ProjectLine is one project in a report.
type ProjectLine struct {
	ProjectID  string    `json:"projectId"`
	Linked     []string  `json:"linked"`
	OldDefault string    `json:"oldDefault,omitempty"`
	NewDefault string    `json:"newDefault,omitempty"`
	State      StepState `json:"state"`
}

// AdoptedAgentLine is one adopted suspended agent in a report.
type AdoptedAgentLine struct {
	AgentID           string    `json:"agentId"`
	ProjectID         string    `json:"projectId"`
	Project           string    `json:"project,omitempty"`
	Slug              string    `json:"slug"`
	Name              string    `json:"name,omitempty"`
	TargetInstanceKey string    `json:"targetInstanceKey"`
	FlatBrokerID      string    `json:"flatBrokerId,omitempty"`
	OwnershipSeeded   StepState `json:"ownershipSeeded"`
	ContainerCleaned  StepState `json:"containerCleaned"`
	HubRepinned       StepState `json:"hubRepinned"`
}

// SkippedAgentLine is one non-adopted agent on the legacy Runtime Broker in a
// report.
type SkippedAgentLine struct {
	AgentID   string `json:"agentId"`
	ProjectID string `json:"projectId,omitempty"`
	Project   string `json:"project,omitempty"`
	Slug      string `json:"slug,omitempty"`
	Name      string `json:"name,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Reason    string `json:"reason"`
}

// WakeListLine is one drained agent in a report's wake list.
type WakeListLine struct {
	AgentID           string      `json:"agentId"`
	ProjectID         string      `json:"projectId,omitempty"`
	Project           string      `json:"project,omitempty"`
	Slug              string      `json:"slug,omitempty"`
	Name              string      `json:"name,omitempty"`
	TargetInstanceKey string      `json:"targetInstanceKey,omitempty"`
	Drain             StepState   `json:"drain"`
	Wake              StepState   `json:"wake"`
	Outcome           WakeOutcome `json:"outcome,omitempty"`
}

// Report is the outcome of --apply, --status, --rollback, or --wake.
type Report struct {
	Mode                    string             `json:"mode"`
	RunID                   string             `json:"runId,omitempty"`
	PlanDigest              string             `json:"planDigest,omitempty"`
	LegacyBrokerID          string             `json:"legacyBrokerId,omitempty"`
	State                   JournalState       `json:"state,omitempty"`
	HostMode                string             `json:"hostMode,omitempty"`
	Instances               []InstanceLine     `json:"instances"`
	PlannedAdoptable        *int               `json:"plannedAdoptable,omitempty"`
	AdoptedAgents           []AdoptedAgentLine `json:"adoptedAgents,omitempty"`
	SkippedAgents           []SkippedAgentLine `json:"skippedAgents,omitempty"`
	WakeList                []WakeListLine     `json:"wakeList,omitempty"`
	Settings                StepState          `json:"settings,omitempty"`
	Projects                []ProjectLine      `json:"projects"`
	SkippedOrphanProjectIDs []string           `json:"skippedOrphanProjectIds,omitempty"`
	Switch                  StepState          `json:"switch,omitempty"`
	// Switched is true once every instance row reports online (--status).
	Switched bool     `json:"switched,omitempty"`
	Notes    []string `json:"notes"`
	Refusal  *Refusal `json:"refusal,omitempty"`
}

// reportFrom fills a report from the journal (states and IDs only).
func reportFrom(mode string, j *Journal) *Report {
	r := &Report{Mode: mode, Instances: []InstanceLine{}, Projects: []ProjectLine{}, Notes: []string{}}
	if j == nil {
		return r
	}
	r.RunID, r.PlanDigest, r.LegacyBrokerID, r.State = j.RunID, j.PlanDigest, j.LegacyBrokerID, j.State
	r.HostMode = j.HostMode
	for _, it := range j.Register {
		r.Instances = append(r.Instances, InstanceLine{Key: it.Key, Name: it.Name, BrokerID: it.BrokerID, RuntimeTargetID: it.RuntimeTargetID, State: it.State})
	}
	if j.PlannedAdoptable != nil {
		v := *j.PlannedAdoptable
		r.PlannedAdoptable = &v
	}
	for _, a := range j.AdoptedAgents {
		r.AdoptedAgents = append(r.AdoptedAgents, AdoptedAgentLine{
			AgentID:           a.AgentID,
			ProjectID:         a.ProjectID,
			Project:           a.Project,
			Slug:              a.Slug,
			Name:              a.Name,
			TargetInstanceKey: a.TargetInstanceKey,
			FlatBrokerID:      a.FlatBrokerID,
			OwnershipSeeded:   a.OwnershipSeeded.State,
			ContainerCleaned:  a.ContainerCleaned.State,
			HubRepinned:       a.HubRepinned.State,
		})
	}
	for _, a := range j.SkippedAgents {
		r.SkippedAgents = append(r.SkippedAgents, SkippedAgentLine(a))
	}
	for _, w := range j.WakeList {
		r.WakeList = append(r.WakeList, WakeListLine{
			AgentID:           w.AgentID,
			ProjectID:         w.ProjectID,
			Project:           w.Project,
			Slug:              w.Slug,
			Name:              w.Name,
			TargetInstanceKey: w.TargetInstanceKey,
			Drain:             w.Drain.State,
			Wake:              w.Wake.State,
			Outcome:           w.Outcome,
		})
	}
	r.Settings = j.Settings.State
	for _, p := range j.Projects {
		r.Projects = append(r.Projects, ProjectLine{ProjectID: p.ProjectID, Linked: append([]string{}, p.Linked...), OldDefault: p.OldDefault, NewDefault: p.NewDefault, State: p.State})
	}
	if len(j.SkippedOrphanProjectIDs) > 0 {
		r.SkippedOrphanProjectIDs = append([]string(nil), j.SkippedOrphanProjectIDs...)
	}
	r.Switch = j.Switch.State
	return r
}

// WriteReportJSON writes r as one indented JSON object.
func WriteReportJSON(w io.Writer, r *Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// WriteReportHuman writes r for a person.
func WriteReportHuman(w io.Writer, r *Report) error {
	var b strings.Builder
	fmt.Fprintf(&b, "convert --%s\n", r.Mode)
	if r.RunID != "" {
		fmt.Fprintf(&b, "Run %s, state %s\n", r.RunID, r.State)
		fmt.Fprintf(&b, "Legacy Runtime Broker: %s\n", r.LegacyBrokerID)
		fmt.Fprintf(&b, "Plan digest: %s\n", r.PlanDigest)
	}
	if len(r.Instances) > 0 {
		b.WriteString("Step 1, register instances:\n")
		for _, in := range r.Instances {
			fmt.Fprintf(&b, "  %s (%s): %s", in.Key, in.Name, in.State)
			if in.BrokerID != "" {
				fmt.Fprintf(&b, ", Runtime Broker %s", in.BrokerID)
			}
			if in.Online != nil {
				if *in.Online {
					b.WriteString(", online")
				} else {
					b.WriteString(", not online")
				}
			}
			b.WriteString("\n")
		}
	}
	if len(r.AdoptedAgents) > 0 || (r.PlannedAdoptable != nil && (*r.PlannedAdoptable > 0 || r.Mode == ModeApply)) {
		if r.PlannedAdoptable != nil {
			drained := 0
			for _, wl := range r.WakeList {
				if wl.Drain == StepDone && wl.Outcome != WakeOutcomeSkipped {
					drained++
				}
			}
			if drained > 0 {
				fmt.Fprintf(&b, "Adopted suspended agents (%d of %d planned + %d drained):\n", len(r.AdoptedAgents), *r.PlannedAdoptable, drained)
			} else {
				fmt.Fprintf(&b, "Adopted suspended agents (%d of %d planned):\n", len(r.AdoptedAgents), *r.PlannedAdoptable)
			}
		} else {
			fmt.Fprintf(&b, "Adopted suspended agents (%d):\n", len(r.AdoptedAgents))
		}
		if len(r.AdoptedAgents) == 0 {
			b.WriteString("  (none)\n")
		}
		for _, a := range r.AdoptedAgents {
			name := reportAgentDisplayName(a.Name, a.Slug, a.AgentID)
			proj := reportAgentProject(a.Project, a.ProjectID)
			if proj != "" {
				fmt.Fprintf(&b, "  %s (%s, project %s) -> %s: ownership=%s, container=%s, hub=%s\n",
					name, a.AgentID, proj, a.TargetInstanceKey, a.OwnershipSeeded, a.ContainerCleaned, a.HubRepinned)
			} else {
				fmt.Fprintf(&b, "  %s (%s) -> %s: ownership=%s, container=%s, hub=%s\n",
					name, a.AgentID, a.TargetInstanceKey, a.OwnershipSeeded, a.ContainerCleaned, a.HubRepinned)
			}
		}
	}
	if len(r.SkippedAgents) > 0 {
		fmt.Fprintf(&b, "Skipped agents (%d):\n", len(r.SkippedAgents))
		for _, a := range r.SkippedAgents {
			name := reportAgentDisplayName(a.Name, a.Slug, a.AgentID)
			proj := reportAgentProject(a.Project, a.ProjectID)
			if proj != "" {
				fmt.Fprintf(&b, "  %s (%s, project %s): phase=%s, reason=%s\n",
					name, a.AgentID, proj, a.Phase, a.Reason)
			} else {
				fmt.Fprintf(&b, "  %s (%s): phase=%s, reason=%s\n",
					name, a.AgentID, a.Phase, a.Reason)
			}
		}
	}
	if len(r.WakeList) > 0 {
		fmt.Fprintf(&b, "Wake list (%d):\n", len(r.WakeList))
		for _, wl := range r.WakeList {
			name := reportAgentDisplayName(wl.Name, wl.Slug, wl.AgentID)
			proj := reportAgentProject(wl.Project, wl.ProjectID)
			target := ""
			if wl.TargetInstanceKey != "" {
				target = " -> " + wl.TargetInstanceKey
			}
			outcome := ""
			if wl.Outcome != "" {
				outcome = ", outcome=" + string(wl.Outcome)
			}
			if proj != "" {
				fmt.Fprintf(&b, "  %s (%s, project %s)%s: drain=%s, wake=%s%s\n",
					name, wl.AgentID, proj, target, wl.Drain, wl.Wake, outcome)
			} else {
				fmt.Fprintf(&b, "  %s (%s)%s: drain=%s, wake=%s%s\n",
					name, wl.AgentID, target, wl.Drain, wl.Wake, outcome)
			}
		}
	}
	if r.Settings != "" {
		fmt.Fprintf(&b, "Step 2, settings: %s\n", r.Settings)
	}
	if len(r.Projects) > 0 {
		b.WriteString("Step 3, projects:\n")
		for _, p := range r.Projects {
			fmt.Fprintf(&b, "  %s: %s, linked %s", p.ProjectID, p.State, strings.Join(p.Linked, ", "))
			if p.NewDefault != "" {
				fmt.Fprintf(&b, ", default %s -> %s", p.OldDefault, p.NewDefault)
			}
			b.WriteString("\n")
		}
	}
	if len(r.SkippedOrphanProjectIDs) > 0 {
		fmt.Fprintf(&b, "Skipped orphaned project_contributors rows (%d): %s\n",
			len(r.SkippedOrphanProjectIDs), strings.Join(r.SkippedOrphanProjectIDs, ", "))
	}
	if r.Switch != "" {
		fmt.Fprintf(&b, "Switch: %s", r.Switch)
		if r.Switched {
			b.WriteString(" (every instance has reported online)")
		}
		b.WriteString("\n")
	}
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "%s\n", n)
	}
	if r.Refusal != nil {
		fmt.Fprintf(&b, "Refused: %s\n", r.Refusal.Error())
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func reportAgentDisplayName(name, slug, id string) string {
	if name != "" {
		return name
	}
	if slug != "" {
		return slug
	}
	return id
}

func reportAgentProject(project, projectID string) string {
	if project != "" {
		return project
	}
	return projectID
}
