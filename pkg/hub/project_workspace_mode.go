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
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The scion.dev/workspace-mode label is create-only and server-owned
// (design #2703 §2.4 / D6): it is set only from the validated
// CreateProjectRequest.WorkspaceMode field, re-derived on clone, and never
// changed through the raw labels map on create, register or PATCH. The
// helpers below implement that matrix for each entry point.

// resolveCreateWorkspaceModeLabels validates a createProject request's
// workspace mode against the project's git-ness and returns the labels map
// to store. A raw labels entry for the workspace-mode key must equal the
// validated mode; when no mode is requested it is stripped.
func resolveCreateWorkspaceModeLabels(mode string, labels map[string]string, isGit bool) (map[string]string, error) {
	if err := store.ValidateWorkspaceMode(mode, isGit); err != nil {
		return nil, err
	}
	raw, hasRaw := labels[store.LabelWorkspaceMode]
	if mode == "" {
		if !hasRaw {
			return labels, nil
		}
		out := maps.Clone(labels)
		delete(out, store.LabelWorkspaceMode)
		return out, nil
	}
	if hasRaw && raw != mode {
		return nil, fmt.Errorf("label %s=%q conflicts with workspaceMode %q; set the workspace mode via workspaceMode only",
			store.LabelWorkspaceMode, raw, mode)
	}
	out := maps.Clone(labels)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out[store.LabelWorkspaceMode] = mode
	return out, nil
}

// resolveRegisterWorkspaceModeLabels validates the workspace-mode label on a
// registerProject request that creates a new (linked) project. Linked
// non-git projects do not support workspace modes (out of scope for v1), so
// any value is rejected for them; git projects keep today's behaviour for
// known values. Unknown values are rejected for both.
func resolveRegisterWorkspaceModeLabels(labels map[string]string, isGit bool) error {
	mode, ok := labels[store.LabelWorkspaceMode]
	if !ok {
		return nil
	}
	if err := store.ValidateWorkspaceMode(mode, isGit); err != nil {
		return err
	}
	if !isGit && mode != "" {
		return fmt.Errorf("label %s is not supported for linked projects without a git remote", store.LabelWorkspaceMode)
	}
	return nil
}

// mergePatchWorkspaceModeLabel applies the server-owned workspace-mode rule
// to a PATCH that replaces a project's labels map wholesale. A replacement
// map without the key keeps the stored value; one that repeats the stored
// value is accepted; any other value (including removing a stored mode by
// setting it empty) is rejected.
func mergePatchWorkspaceModeLabel(stored, updates map[string]string) (map[string]string, error) {
	storedMode, storedHas := stored[store.LabelWorkspaceMode]
	newMode, newHas := updates[store.LabelWorkspaceMode]
	if newHas {
		if !storedHas || newMode != storedMode {
			return nil, fmt.Errorf("label %s is immutable after project creation", store.LabelWorkspaceMode)
		}
		return updates, nil
	}
	if !storedHas {
		return updates, nil
	}
	out := maps.Clone(updates)
	if out == nil {
		// maps.Clone(nil) is nil; a nil updates map still keeps the label.
		out = make(map[string]string, 1)
	}
	out[store.LabelWorkspaceMode] = storedMode
	return out, nil
}

// rejectProjectOriginLabel refuses a client-supplied project-origin label
// (store.LabelProjectOrigin is server-owned) on create and register.
func rejectProjectOriginLabel(labels map[string]string) error {
	if _, ok := labels[store.LabelProjectOrigin]; ok {
		return fmt.Errorf("label %s is server-owned and cannot be set", store.LabelProjectOrigin)
	}
	return nil
}

// mergePatchProjectOriginLabel keeps the stored project-origin label across
// a PATCH that replaces the labels map: a replacement that repeats the
// stored value (or omits the key) keeps it; any other value, or setting it
// on a project without one, is rejected.
func mergePatchProjectOriginLabel(stored, updates map[string]string) (map[string]string, error) {
	storedVal, storedHas := stored[store.LabelProjectOrigin]
	newVal, newHas := updates[store.LabelProjectOrigin]
	if newHas {
		if !storedHas || newVal != storedVal {
			return nil, fmt.Errorf("label %s is server-owned and cannot be changed", store.LabelProjectOrigin)
		}
		return updates, nil
	}
	if !storedHas {
		return updates, nil
	}
	out := maps.Clone(updates)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out[store.LabelProjectOrigin] = storedVal
	return out, nil
}

// deriveCloneWorkspaceMode returns the workspace-mode label a project clone
// gets from its source's label: the source's mode is carried when it is
// valid for the CLONE's git-ness (i.e. after any gitRemote override), and
// dropped ("") otherwise. A non-git per-agent (empty-per-agent) template
// stays per-agent; with a git-remote override it becomes git per-agent
// (clone-per-agent). A legacy raw canonical "empty-per-agent" label is
// normalised to "per-agent" only on a non-git source, where
// Project.IsEmptyPerAgent honours it; on a git source it never meant
// empty-per-agent, so it is dropped rather than carried as "per-agent".
// Unknown values are dropped defensively.
func deriveCloneWorkspaceMode(srcLabel string, srcIsGit, cloneIsGit bool) string {
	if srcLabel == string(store.SharingModeEmptyPerAgent) {
		if srcIsGit {
			return ""
		}
		srcLabel = store.WorkspaceModePerAgent
	}
	if srcLabel == "" || store.ValidateWorkspaceMode(srcLabel, cloneIsGit) != nil {
		return ""
	}
	return srcLabel
}

// dispatchWorkspaceMode returns the workspace-mode value sent to the broker
// (wire WorkspaceMode, start spec, SCION_WORKSPACE_MODE) for project. The
// broker resolves it label-only (store.ResolveWorkspaceSharingMode), without
// knowing the project's git-ness, so the value must resolve there to the
// same mode as project.SharingMode() on the hub (design #2703 §2.3):
//   - empty-per-agent sends the canonical value, never the bare "per-agent"
//     label, which the broker would map to clone-per-agent;
//   - a git project with no label, or a label that does not resolve to its
//     mode (an unknown value, or a legacy raw "empty-per-agent"), sends the
//     canonical "clone-per-agent", matching the per-agent clone agent create
//     gives it; the broker would map an empty value to shared-plain;
//   - a non-git project whose stored label does not fit (e.g.
//     "worktree-per-agent") sends "", so the broker sees an unlabelled
//     project, matching the hub's shared-plain resolution;
//   - any other label is forwarded unchanged, as before.
//
// A nil project yields "": there is no mode to assert. This matches the
// dispatcher's own no-project path (resolveDispatchProjectInfo returns empty
// info, with no project slug), and inventing a mode would be wrong; an
// empty-per-agent project is never nil, so nothing is opened up by it.
func dispatchWorkspaceMode(project *store.Project) string {
	if project == nil {
		return ""
	}
	mode := project.SharingMode()
	if mode == store.SharingModeEmptyPerAgent {
		return string(store.SharingModeEmptyPerAgent)
	}
	label := project.Labels[store.LabelWorkspaceMode]
	if store.ResolveWorkspaceSharingMode(label) != mode {
		if mode == store.SharingModeSharedPlain {
			return ""
		}
		return string(mode)
	}
	return label
}

// mountsHubProjectWorkspace reports whether agents of project mount the
// project workspace the hub serves (projectWorkspaceResolved). True for
// hub-managed (non-git) and shared-workspace git projects; false for
// per-agent git modes and for empty-per-agent, whose per-agent directories
// are private and broker-local (design #2703).
func mountsHubProjectWorkspace(project *store.Project) bool {
	if project == nil || project.IsEmptyPerAgent() {
		return false
	}
	return project.GitRemote == "" || project.IsSharedWorkspace()
}

// brokerLacksEmptyPerAgentDetail is the user-facing tail of the 412 the web
// and CLI show verbatim. Upgrading does not help a Cloud Run or Substrate
// broker, so it names the cause and the brokers that can run the project.
const brokerLacksEmptyPerAgentDetail = `cannot run "Empty directory per agent" (empty-per-agent) workspaces ` +
	"(Cloud Run and Substrate brokers, and brokers older than this release, lack support); " +
	"pick a Docker, Podman, Apple or Kubernetes broker"

// errBrokerLacksEmptyPerAgent is returned when an empty-per-agent agent would
// be dispatched to a runtime broker that does not advertise the
// emptyPerAgentWorkspace capability. Handlers map it to 412.
var errBrokerLacksEmptyPerAgent = errors.New("runtime broker " + brokerLacksEmptyPerAgentDetail)

// brokerLacksEmptyPerAgentError wraps errBrokerLacksEmptyPerAgent with the
// broker's display name.
type brokerLacksEmptyPerAgentError struct{ broker string }

func (e *brokerLacksEmptyPerAgentError) Error() string {
	if e.broker == "" {
		return errBrokerLacksEmptyPerAgent.Error()
	}
	return fmt.Sprintf("broker %s %s", e.broker, brokerLacksEmptyPerAgentDetail)
}

func (e *brokerLacksEmptyPerAgentError) Unwrap() error { return errBrokerLacksEmptyPerAgent }

// checkEmptyPerAgentBrokerCapability fails closed when project is
// empty-per-agent and broker does not advertise the emptyPerAgentWorkspace
// capability (design #2703 D3). An old broker given an empty Workspace could
// mount the shared project directory, breaking isolation. Returns nil for
// every other project.
func checkEmptyPerAgentBrokerCapability(project *store.Project, broker *store.RuntimeBroker) error {
	if project == nil || !project.IsEmptyPerAgent() {
		return nil
	}
	if broker != nil && broker.Capabilities != nil && broker.Capabilities.EmptyPerAgentWorkspace {
		return nil
	}
	name := ""
	if broker != nil {
		name = broker.Name
		if name == "" {
			name = broker.ID
		}
	}
	return &brokerLacksEmptyPerAgentError{broker: name}
}

// writeWorkspaceModeCapabilityError writes the 412 response for err if it is
// an unsupported workspace-mode capability error (empty-per-agent on a broker
// without emptyPerAgentWorkspace, or worktree-per-agent on Cloud Run) and
// reports whether it did.
func writeWorkspaceModeCapabilityError(w http.ResponseWriter, err error) bool {
	if !isUnsupportedWorkspaceModeError(err) {
		return false
	}
	writeError(w, http.StatusPreconditionFailed, ErrCodeUnsupportedCapability, err.Error(), nil)
	return true
}

// isUnsupportedWorkspaceModeError reports whether err is a fail-closed hub
// refusal for a workspace sharing mode the target broker or runtime does not
// support.
func isUnsupportedWorkspaceModeError(err error) bool {
	return errors.Is(err, errBrokerLacksEmptyPerAgent) || errors.Is(err, errCloudRunLacksWorktreePerAgent)
}

// cloudRunLacksWorktreePerAgentDetail is the user-facing tail of the 412
// returned when a worktree-per-agent project targets Cloud Run Instances
// (ptone/scion#7865). The web and CLI display it verbatim, so it names the
// mode, Cloud Run, the supported Cloud Run modes, and the broker remedies.
const cloudRunLacksWorktreePerAgentDetail = `cannot run "Worktree per agent" (worktree-per-agent) workspaces on Cloud Run: ` +
	`Cloud Run supports "Clone per agent" (clone-per-agent) and "Shared workspace" (shared-plain) modes; ` +
	`recreate the project in one of those modes or pick a Docker, Podman or Apple broker`

// errCloudRunLacksWorktreePerAgent is returned when a worktree-per-agent agent
// would be dispatched to a Cloud Run Instances runtime. Handlers map it to 412.
var errCloudRunLacksWorktreePerAgent = errors.New("runtime broker " + cloudRunLacksWorktreePerAgentDetail)

type cloudRunLacksWorktreePerAgentError struct {
	broker  string
	profile string
}

func (e *cloudRunLacksWorktreePerAgentError) Error() string {
	switch {
	case e.broker != "" && e.profile != "":
		return fmt.Sprintf("broker %s (profile %q) %s", e.broker, e.profile, cloudRunLacksWorktreePerAgentDetail)
	case e.broker != "":
		return fmt.Sprintf("broker %s %s", e.broker, cloudRunLacksWorktreePerAgentDetail)
	default:
		return errCloudRunLacksWorktreePerAgent.Error()
	}
}

func (e *cloudRunLacksWorktreePerAgentError) Unwrap() error { return errCloudRunLacksWorktreePerAgent }

// checkWorktreePerAgentCloudRun fails closed when project uses
// worktree-per-agent and the target broker/profile resolves to Cloud Run
// Instances ("cloudrun" or "cloudrun-instances"; not "cloudrun-sandbox").
// When a multi-profile broker's profile cannot be resolved on the hub, this
// returns nil and the runtime broker's own start-context gate refuses before
// any worktree or project side effect.
func checkWorktreePerAgentCloudRun(project *store.Project, broker *store.RuntimeBroker, profileName string, agent *store.Agent) error {
	if project == nil || !project.IsWorktreePerAgent() {
		return nil
	}
	if profileName == "" && agent != nil && agent.AppliedConfig != nil {
		profileName = agent.AppliedConfig.Profile
	}
	if profileName == ManagedAgentsProfile {
		return nil
	}
	brokerName := ""
	if broker != nil {
		brokerName = broker.Name
		if brokerName == "" {
			brokerName = broker.ID
		}
	}
	if agent != nil {
		if isCloudRunProfileType(strings.ToLower(strings.TrimSpace(agent.PinnedRuntimeTargetType))) ||
			isCloudRunProfileType(strings.ToLower(strings.TrimSpace(agent.Runtime))) {
			return &cloudRunLacksWorktreePerAgentError{broker: brokerName}
		}
	}
	if broker == nil {
		return nil
	}
	if broker.RuntimeTarget != nil && isCloudRunProfileType(strings.ToLower(strings.TrimSpace(broker.RuntimeTarget.Type))) {
		return &cloudRunLacksWorktreePerAgentError{broker: brokerName}
	}
	effProfile := effectiveRuntimeProfileName(profileName, project)
	resolvedProfile, rtType, ok := resolveAgentRuntimeProfileType(broker, effProfile)
	if ok {
		if isCloudRunProfileType(strings.ToLower(strings.TrimSpace(rtType))) {
			prof := ""
			if len(broker.Profiles) > 1 {
				prof = resolvedProfile
			}
			return &cloudRunLacksWorktreePerAgentError{broker: brokerName, profile: prof}
		}
		return nil
	}
	if len(broker.Profiles) > 0 {
		allCloudRun := true
		for _, p := range broker.Profiles {
			if !isCloudRunProfileType(strings.ToLower(strings.TrimSpace(p.Type))) {
				allCloudRun = false
				break
			}
		}
		if allCloudRun {
			return &cloudRunLacksWorktreePerAgentError{broker: brokerName}
		}
	}
	return nil
}

// requireWorkspaceModeBrokerCapability is the handler-side gate: it loads
// brokerID and writes a 412 when the project's workspace sharing mode is not
// supported by the target broker/profile (empty-per-agent on a broker without
// emptyPerAgentWorkspace, or worktree-per-agent on Cloud Run). Returns false
// when a response was written.
func (s *Server) requireWorkspaceModeBrokerCapability(ctx context.Context, w http.ResponseWriter, project *store.Project, brokerID, profileName string, agent *store.Agent) bool {
	if project == nil || (!project.IsEmptyPerAgent() && !project.IsWorktreePerAgent()) || brokerID == "" {
		return true
	}
	broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if err := checkEmptyPerAgentBrokerCapability(project, broker); writeWorkspaceModeCapabilityError(w, err) {
		return false
	}
	if err := checkWorktreePerAgentCloudRun(project, broker, profileName, agent); writeWorkspaceModeCapabilityError(w, err) {
		return false
	}
	return true
}

// requireWorkspaceModeBrokerCapabilityForAgent checks workspace-mode broker
// compatibility for an existing agent: it loads the agent's project and checks
// its assigned broker and profile. A project lookup error fails closed; a
// missing project has nothing to gate.
func (s *Server) requireWorkspaceModeBrokerCapabilityForAgent(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool {
	if agent.ProjectID == "" {
		return true
	}
	project, err := s.store.GetProject(ctx, agent.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return true
	}
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	return s.requireWorkspaceModeBrokerCapability(ctx, w, project, agent.RuntimeBrokerID, "", agent)
}

// workspaceOnRemoteBrokers reports whether project's workspace lives on
// its remote brokers rather than with the hub: a LINKED non-git project
// (registered from an existing checkout) on a local-backend hub. Each remote
// broker keeps that workspace in its own project directory, populated by the
// CLI workspace bootstrap and `scion sync to`, so a remote broker without a
// local path is not refused by remoteBrokerWorkspaceRefusal (creates with
// nothing to upload are refused earlier with a 400 validation error in
// createAgent, ptone/scion#6935), and the hub's Files tab answers 409 for it
// unless the co-located broker serves it. On a shared backend the project
// resolves to its projects/<uuid>/workspace like any other.
func (s *Server) workspaceOnRemoteBrokers(project *store.Project) bool {
	return project != nil && !s.workspaceBackendShared() && project.GitRemote == "" && project.IsLinkedOrigin()
}

// remoteBrokerWorkspaceRefusal decides whether a remote (non-embedded)
// runtime broker can run an agent of a project whose agents mount the hub's
// project workspace (mountsHubProjectWorkspace). The broker can when it has
// a linked local path for the project, or when the hub's workspace storage
// is a shared backend and the broker reports the same backend in its
// heartbeat descriptor. Otherwise it returns the 409 message (a remote
// broker without the shared storage).
func (s *Server) remoteBrokerWorkspaceRefusal(ctx context.Context, project *store.Project, brokerID string) (string, bool) {
	if provider, err := s.store.GetProjectProvider(ctx, project.ID, brokerID); err == nil && provider.LocalPath != "" {
		return "", false
	}
	const tail = "; use a co-located runtime broker, configure shared workspace storage (nfs) on the hub and the broker, " +
		"or use a per-agent workspace mode (clone-per-agent)"
	if s.workspaceOnRemoteBrokers(project) {
		return "", false
	}
	if !s.workspaceBackendShared() {
		// A hub-managed project, whose workspace the hub holds, is refused.
		return "this project's shared workspace lives on the hub's local disk, which a remote runtime broker cannot reach" + tail, true
	}
	hubBackend := s.config.ProjectStorageConfig.EffectiveBackend()
	broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
	if err != nil || broker == nil || broker.WorkspaceStorage == nil || broker.WorkspaceStorage.Backend != hubBackend {
		return fmt.Sprintf("the runtime broker does not report the hub's shared workspace storage (%s)", hubBackend) + tail, true
	}
	return "", false
}
