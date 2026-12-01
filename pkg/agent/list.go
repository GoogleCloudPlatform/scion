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

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// List returns the agents the runtime reports, plus "created" agents that
// exist on disk but have no container yet.
//
// The runtime layer applies filter to each container's labels. The on-disk
// scan applies the same filter through the same matcher
// (scionruntime.LabelsMatchFilter), evaluated against createdAgentLabels:
// an approximation, from what was recorded at create time, of the label
// set the agent's container would carry once started. Per key:
//
//   - scion.agent: always "true" for an on-disk agent.
//   - scion.name: the agent directory name (a slug).
//   - scion.project, scion.project_path: the scanned project's name and path.
//   - scion.project_id: the project's Hub-linked project ID, the value the
//     container label is populated from; empty for an unlinked project, so a
//     project ID filter never matches its created agents (nor its containers).
//   - scion.template, scion.harness_config: the values recorded when the
//     agent was created. Start may resolve them again, so the running
//     container's labels can differ.
//   - scion.harness_auth: resolved only at start, so it is empty for a
//     created agent and a non-empty filter never matches one.
//   - status: no agent carries a "status" label, so a status filter matches
//     no created agent, exactly as it matches no container.
//   - Any other key (for example agent_id, assigned only at start) is unknown
//     to a created agent and never matches.
//
// The scan runs only when filter carries scion.project_path, or when filter
// is empty or only {scion.agent: true} (the current and global projects).
func (m *AgentManager) List(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
	agents, err := m.listRuntime(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Also find "created" agents that don't have a container yet. An explicit
	// project path identifies which local project directory to scan.
	var projectsToScan []string
	projectPath := filter["scion.project_path"]
	if projectPath != "" {
		projectsToScan = append(projectsToScan, projectPath)
	} else if len(filter) == 0 || (len(filter) == 1 && filter["scion.agent"] == "true") {
		// Default: scan current resolved project dir and global dir
		pd, _ := config.GetResolvedProjectDir("")
		if pd != "" {
			projectsToScan = append(projectsToScan, pd)
		}
		gd, _ := config.GetGlobalDir()
		if gd != "" && gd != pd {
			projectsToScan = append(projectsToScan, gd)
		}
	}

	runningNames := make(map[string]bool)
	runtimePhases := make(map[string]string, len(agents))
	for i := range agents {
		// startFailed is set when the failed-start overlay below shows this
		// entry as error; the runtime-starting override then leaves it.
		startFailed := false
		// Capture the runtime's Phase before agent-info.json overwrites it.
		// The runtime Phase (derived from container state) is authoritative
		// for running/stopped reconciliation below.
		runtimePhases[agents[i].Name] = agents[i].Phase
		runningNames[agents[i].Name] = true
		// A vanished-pod report (a Kubernetes pod already removed by a
		// preemption or eviction) describes a previous generation: neither
		// merge the agent's local files into it nor persist its terminal
		// phase there. A start may be provisioning the next generation,
		// whose agent-info.json must not be rewritten to the old pod's
		// phase. The hub learns the reason from the heartbeat.
		if agents[i].ProjectPath != "" && !scionruntime.IsVanishedPodReport(agents[i]) {
			// ResolveAgentDir probes both worktree and shared-workspace
			// layouts (see .design/hub-shared-workspace-isolation.md) since
			// the runtime label set doesn't carry the workspace mode.
			agentDir := config.ResolveAgentDir(agents[i].ProjectPath, agents[i].Name)
			scionJSON := filepath.Join(agentDir, "scion-agent.json")
			agentHome := config.GetAgentHomePath(agents[i].ProjectPath, agents[i].Name)
			agentInfoJSON := filepath.Join(agentHome, "agent-info.json")
			terminalPhase := terminalRuntimePhase(agents[i])

			// Profile and harness config come from the broker-side agent
			// dir (brokerRecordedSettings), never from agent-info.json in
			// the agent home; the runtime comes from the runtime entry.
			recordedProfile, recordedHarnessConfig := brokerRecordedSettings(agentDir)
			agents[i].Profile = recordedProfile
			if agents[i].HarnessConfig == "" {
				agents[i].HarnessConfig = recordedHarnessConfig
			}

			// Try agent-info.json first for latest status from container
			// (read confined to the agent home; a link there is refused).
			var parsedInfo *api.AgentInfo
			if data, err := readHomeAgentInfo(agentHome); err == nil {
				var info api.AgentInfo
				if err := json.Unmarshal(data, &info); err == nil {
					parsedInfo = &info
					if terminalPhase == "" && runtimePhases[agents[i].Name] != string(state.PhaseSuspended) {
						agents[i].Phase = info.Phase
						agents[i].Activity = info.Activity
						agents[i].InitRunID = info.InitRunID
					}
					if agents[i].Template == "" {
						agents[i].Template = info.Template
					}
					if info.Detail != nil {
						agents[i].Detail = info.Detail
					}
				}
			}

			if terminalPhase != "" {
				agents[i].Phase = terminalPhase
				agents[i].Activity = ""
				agents[i].InitRunID = ""
				// Best-effort convergence: only persist if on-disk state
				// differs from the terminal phase we want to record.
				// An owned manager writes only under a trusted project path.
				if parsedInfo != nil && (parsedInfo.Phase != terminalPhase || parsedInfo.Activity != "") && m.mayWriteEntryPath(agents[i]) {
					if err := persistAgentInfoState(agentInfoJSON, terminalPhase, ""); err != nil {
						slog.Debug("failed to persist terminal agent state", "path", agentInfoJSON, "err", err)
					}
				}
			}

			// A failed start recorded in the host state file
			// (ptone/scion#4815) shows as error, for the run this container
			// belongs to only, and not once the runtime reports the
			// container running. The run is the entry's run ID: every start
			// clears the record before Runtime.Run and carries a new run
			// ID, so a start in progress never matches a stale record.
			//
			// A runtime-reported "starting" does not suppress the overlay
			// (ptone/scion#5373): a failed synchronous start can leave this
			// run's entry starting (a Kubernetes pod left Pending), and it
			// shows as error. The broker heartbeat uses List, so it reports
			// such an agent to the hub as error too, the report from before
			// the Kubernetes pod list gave "starting" (ptone/scion#5365).
			// Cloud Run sandbox entries are unchanged: their List reports no
			// ProjectPath, so this block is never reached for them; the
			// broker heartbeat (an unfiltered List) still reports a failed
			// start's leftover Starting entry as starting.
			//
			// Display-only and fail-quiet: HubProjectID is the container's
			// project-id label (set at create; a local CLI start fills it
			// from project settings), so this must never feed a delete,
			// cleanup or ownership decision. Any refusal, error or invalid
			// record means no overlay.
			if rp := runtimePhases[agents[i].Name]; rp != string(state.PhaseRunning) &&
				agents[i].RunID != "" && agents[i].Phase != "deleted" {
				t := RunOwnerTarget{
					ProjectPath:  agents[i].ProjectPath,
					AgentName:    agents[i].Name,
					HubProjectID: projectkeys.ProjectIDFromLabels(agents[i].Labels),
				}
				if startFailedForDisplay(t, agentDir) == agents[i].RunID {
					agents[i].Phase = string(state.PhaseError)
					agents[i].Activity = ""
					startFailed = true
				}
			}

			// Use agent-info.json mtime as LastSeen for local agents
			if fi, err := os.Lstat(agentInfoJSON); err == nil {
				agents[i].LastSeen = fi.ModTime()
			}

			// Then load scion-agent.json for legacy support or missing fields
			if data, err := os.ReadFile(scionJSON); err == nil {
				var cfg api.ScionConfig
				if err := json.Unmarshal(data, &cfg); err == nil && cfg.Info != nil {
					if agents[i].Phase == "" {
						agents[i].Phase = cfg.Info.Phase
					}
					if agents[i].Runtime == "" {
						agents[i].Runtime = cfg.Info.Runtime
					}
					if agents[i].Profile == "" {
						agents[i].Profile = cfg.Info.Profile
					}
					if agents[i].Template == "" {
						agents[i].Template = cfg.Info.Template
					}
					if agents[i].HarnessConfig == "" {
						agents[i].HarnessConfig = cfg.Info.HarnessConfig
					}
				}
			}
		}

		// Reconcile phase with actual container status.
		// The runtime Phase (captured before agent-info.json merge) is
		// authoritative for whether the container is running or stopped.
		runtimePhase := runtimePhases[agents[i].Name]
		isContainerRunning := runtimePhase == string(state.PhaseRunning)
		isContainerStopped := runtimePhase == string(state.PhaseStopped) || runtimePhase == string(state.PhaseError)

		if isContainerRunning && (agents[i].Phase == string(state.PhaseStopped) || agents[i].Phase == string(state.PhaseSuspended)) {
			agents[i].Phase = string(state.PhaseRunning)
		}
		if isContainerStopped {
			// A non-zero exit code means the agent crashed; map to error
			// (restartable) rather than a clean stop. A zero exit (or no
			// exit code) is a clean stop.
			exitCode := 0
			hasCode := agents[i].ExitCode != nil
			if hasCode {
				exitCode = *agents[i].ExitCode
			}
			crashed := (hasCode && exitCode != 0) || runtimePhase == string(state.PhaseError)
			p := state.Phase(agents[i].Phase)
			switch p {
			case state.PhaseRunning:
				if crashed {
					agents[i].Phase = string(state.PhaseError)
				} else {
					agents[i].Phase = string(state.PhaseStopped)
				}
				agents[i].Activity = ""
			case state.PhaseCloning, state.PhaseStarting, state.PhaseProvisioning:
				// Container exited during a pre-running phase (e.g. clone failure
				// where agent-info.json wasn't updated). Mark as error so the
				// UI doesn't show a stale "cloning" or "starting" phase.
				agents[i].Phase = string(state.PhaseError)
				agents[i].Activity = ""
			case state.PhaseError, state.PhaseStopped, state.PhaseHalted:
				// Already terminal — preserve as-is
			}
		}
		// A runtime that reports "starting" is authoritative: its start
		// has not been confirmed (for example, one interrupted by a
		// crash), so agent-info.json's phase — "created" from
		// provisioning, or a previous run's "stopped", "error" or
		// "running" — must not replace it. Otherwise list and the
		// broker heartbeat would report a live start as stopped or as
		// running (ptone/scion#4756). A failed start recorded for this
		// run (startFailed, above) is not live and keeps its error
		// (ptone/scion#5373).
		if runtimePhase == string(state.PhaseStarting) && !startFailed {
			agents[i].Phase = string(state.PhaseStarting)
			agents[i].Activity = ""
		}
		// A runtime that reports "suspended" (e.g. a natively checkpointed
		// Substrate microVM) is authoritative over a stale "running" phase or
		// activity in host-side agent-info.json, without mutating agent-info.json
		// on disk while the checkpointed entry lives.
		if runtimePhase == string(state.PhaseSuspended) && !startFailed {
			agents[i].Phase = string(state.PhaseSuspended)
			agents[i].Activity = ""
		}
	}

	for _, gp := range projectsToScan {
		// Walk both the in-project agents dir (worktree-mode agents) and the
		// external split-storage agents dir (shared-workspace agents, whose
		// state lives outside the project tree per
		// .design/hub-shared-workspace-isolation.md).
		seenNames := make(map[string]bool)
		dirsToScan := []string{filepath.Join(gp, "agents")}
		if extDir, err := config.GetGitProjectExternalAgentsDir(gp); err == nil && extDir != "" {
			dirsToScan = append(dirsToScan, extDir)
		}
		projectName := config.GetProjectName(gp)
		projectIDLabel := lazyHubProjectID(gp)
		for _, agentsDir := range dirsToScan {
			entries, err := os.ReadDir(agentsDir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				if runningNames[e.Name()] || seenNames[e.Name()] {
					continue
				}
				seenNames[e.Name()] = true

				// Check scion-agent.json and home/agent-info.json
				agentDir := filepath.Join(agentsDir, e.Name())
				agentScionJSON := filepath.Join(agentDir, "scion-agent.json")
				agentHome := config.GetAgentHomePath(gp, e.Name())
				agentInfoJSON := filepath.Join(agentHome, "agent-info.json")

				var info *api.AgentInfo

				// Try agent-info.json first (read confined to the agent home)
				if data, err := readHomeAgentInfo(agentHome); err == nil {
					var ai api.AgentInfo
					if err := json.Unmarshal(data, &ai); err == nil {
						info = &ai
					}
				}

				// Fallback to scion-agent.json if info is missing (legacy)
				if info == nil {
					if data, err := os.ReadFile(agentScionJSON); err == nil {
						var cfg api.ScionConfig
						if err := json.Unmarshal(data, &cfg); err == nil {
							info = cfg.Info
						}
					}
				}

				// If we still have no info, check if scion-agent.json exists at all to confirm it's an agent
				// but we can't report much.
				if info == nil {
					if _, err := os.Stat(agentScionJSON); err == nil {
						// It's an agent directory but we can't read info.
						// Maybe report minimal info?
						info = &api.AgentInfo{
							Name:    e.Name(),
							Project: projectName,
							Phase:   "unknown",
						}
					} else {
						continue
					}
				}

				// Profile and harness config come from the broker-side agent
				// dir, never from agent-info.json in the agent home, which
				// records no runtime either for an agent without a runtime
				// entry (brokerRecordedSettings). info is a copy, so the
				// file's values are not used below.
				recorded := *info
				recorded.Profile, recorded.HarnessConfig = brokerRecordedSettings(agentDir)
				recorded.Runtime = ""
				info = &recorded

				if !scionruntime.LabelsMatchFilter(createdAgentLabels(e.Name(), projectName, gp, info, filter, projectIDLabel), filter) {
					continue
				}
				// An owned manager sees only the file-only agents its
				// instance's durable ownership record claims.
				if m.owner != nil && !m.ownsFileAgent(projectIDLabel(), e.Name()) {
					continue
				}

				agentEntry := api.AgentInfo{
					Name:            e.Name(),
					Template:        info.Template,
					HarnessConfig:   info.HarnessConfig,
					Project:         projectName,
					ProjectPath:     gp,
					ContainerStatus: "created",
					Image:           info.Image,
					Phase:           info.Phase,
					Activity:        info.Activity,
					Runtime:         info.Runtime,
					Profile:         info.Profile,
					// No container and phase "created": provisioned by a
					// local scion create but never started (ptone/scion#2875).
					ProvisionedOnly: info.Phase == string(state.PhaseCreated) && info.DeletedAt.IsZero(),
				}

				// A failed start recorded in the host state file
				// (ptone/scion#4815) shows as error. Display-only and
				// fail-quiet: it must never feed a delete, cleanup or
				// ownership decision. With no container there is no
				// broker-held hub identity here, so the record is read
				// only where the host state contract allows it without
				// one: HubProjectID "" and SharedWorkspace false (the
				// resolver then refuses a .scion marker or a symlinked or
				// missing .scion), and only when the resolver places the
				// file in this agent dir (a shared-workspace agent's
				// external dir never matches). Nothing from the project
				// tree feeds the identity. Any refusal, error or invalid
				// record means no overlay.
				if info.DeletedAt.IsZero() && info.Phase != "deleted" {
					t := RunOwnerTarget{ProjectPath: gp, AgentName: e.Name()}
					if startFailedForDisplay(t, agentDir) != "" {
						agentEntry.Phase = string(state.PhaseError)
						agentEntry.Activity = ""
						agentEntry.ProvisionedOnly = false
					}
				}

				// Use agent-info.json mtime as LastSeen for local agents
				if fi, err := os.Lstat(agentInfoJSON); err == nil {
					agentEntry.LastSeen = fi.ModTime()
				}

				// Warn about stale soft-deleted agents
				if !info.DeletedAt.IsZero() {
					agentEntry.Warnings = append(agentEntry.Warnings,
						fmt.Sprintf("soft-deleted at %s", clitime.Format(info.DeletedAt, clitime.Minute)))
				}

				agents = append(agents, agentEntry)
			}
		}
	}

	return agents, nil
}

// brokerRecordedSettings returns the settings profile recorded in agentDir's
// image provenance and the harness-config recorded in its scion-agent config
// (harnessConfigInAgentDir), each "" when there is none or it cannot be read. Both files are in the
// broker-side agent dir, outside every container mount, so List reports
// them rather than the copies in agent-info.json in the agent home. An agent
// provisioned before image provenance was recorded reports no profile.
func brokerRecordedSettings(agentDir string) (profile, harnessConfig string) {
	if p, err := readImageProvenance(agentDir); err == nil && p != nil {
		profile = p.Profile
	}
	return profile, harnessConfigInAgentDir(agentDir)
}

// createdAgentLabels approximates the label set a created agent's
// container would carry once started (see the Labels/Annotations built for
// runtime.RunConfig in run.go), for matching List's filter against an
// on-disk agent. Template and harness config are the values recorded at
// create time (start may resolve them again); harness auth is resolved only
// at start, so it is normally empty here. projectID is consulted only when filter asks for the
// project ID, because resolving it loads the project's settings.
func createdAgentLabels(name, projectName, projectPath string, info *api.AgentInfo, filter map[string]string, projectID func() string) map[string]string {
	labels := map[string]string{
		"scion.agent":          "true",
		"scion.name":           name,
		"scion.template":       info.Template,
		"scion.harness_config": info.HarnessConfig,
		"scion.harness_auth":   info.HarnessAuth,
	}
	for k, v := range projectkeys.ProjectNameLabels(projectName) {
		labels[k] = v
	}
	for k, v := range projectkeys.ProjectPathLabels(projectPath) {
		labels[k] = v
	}
	if _, ok := filter[projectkeys.LabelProjectID]; ok {
		if id := projectID(); id != "" {
			for k, v := range projectkeys.ProjectIDLabels(id) {
				labels[k] = v
			}
		}
	}
	return labels
}

// lazyHubProjectID returns a memoised lookup of projectDir's Hub-linked
// project ID (settings.Hub.ProjectID), the value run.go labels a locally
// started container with. It is not the local project-id marker that
// agent-info.json records as ProjectID.
func lazyHubProjectID(projectDir string) func() string {
	var (
		loaded bool
		id     string
	)
	return func() string {
		if !loaded {
			loaded = true
			if settings, _, err := config.LoadEffectiveSettings(projectDir); err == nil && settings != nil && settings.Hub != nil {
				id = settings.Hub.ProjectID
			}
		}
		return id
	}
}

func terminalRuntimePhase(agent api.AgentInfo) string {
	switch state.Phase(agent.Phase) {
	case state.PhaseStopped, state.PhaseError, state.PhaseHalted:
		return agent.Phase
	case state.PhaseCreated, state.PhaseProvisioning, state.PhaseCloning,
		state.PhaseStarting, state.PhaseRunning, state.PhaseStopping, state.PhaseSuspended:
		return ""
	}
	if agent.Phase != scionruntime.LegacyAgentPhaseEnded {
		return ""
	}
	if agent.ExitCode != nil && *agent.ExitCode != 0 {
		return string(state.PhaseError)
	}
	return string(state.PhaseStopped)
}

// persistAgentInfoState records phase and activity in the agent-info.json at
// path (in the agent home, its directory). Locked read-modify-write (see
// updateSavedAgentInfo, #4681), confined to the home (updateHomeAgentInfo).
func persistAgentInfoState(path, phase, activity string) error {
	if filepath.Base(path) != agentInfoFileName {
		return fmt.Errorf("persistAgentInfoState: %s is not an %s", path, agentInfoFileName)
	}
	return updateHomeAgentInfo(filepath.Dir(path), false, func(data []byte) ([]byte, error) {
		var info api.AgentInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return nil, err
		}

		if info.Phase == phase && info.Activity == activity {
			return nil, nil
		}

		info.Phase = phase
		info.Activity = activity

		return marshalAgentInfoKeepUnknown(data, &info)
	})
}
