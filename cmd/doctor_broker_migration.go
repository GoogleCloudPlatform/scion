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

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerconvert"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	entagent "github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/hubsetting"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	doctorBrokerMigrationCheckName       = "broker-migration-readiness"
	brokerMigrationPreflightCheckName    = "broker.migration_readiness"
	brokerMigrationPreflightTimeout      = 30 * time.Second
	brokerMigrationPreflightQueryTimeout = 25 * time.Second
	doctorMigrationK8sFilesAbsentNote    = "Kubernetes runtime entries detected: note that Kubernetes flat instances do not yet prove FilesAbsent on startup reconcile (ptone/scion#5778); verify K8s lifecycle parity before cutting over K8s brokers"
	doctorMigrationDefaultRemediation    = "Run 'scion runtime-broker convert --plan' on legacy broker hosts and drain unpinned agents via 'scion agent reincarnate --broker <target>'"
)

// brokerMigrationHostInput captures host-local state for the
// broker-migration-readiness check so tests can inject synthetic host fixtures
// without touching the real filesystem or Docker daemon.
type brokerMigrationHostInput struct {
	instances           []config.V1RuntimeBrokerInstanceConfig
	instancesErr        error
	settings            *config.VersionedSettings
	settingsErr         error
	configuredRuntimes  map[string]bool
	configuredKnown     bool
	journal             *brokerconvert.Journal
	journalErr          error
	unlabeledContainers []string
	dockerProbeErr      error
	dockerProbed        bool
}

// brokerMigrationHubInput captures Hub fleet state for the
// broker-migration-readiness check.
type brokerMigrationHubInput struct {
	hubEP             string
	connected         bool
	brokers           []hubclient.RuntimeBroker
	brokersTruncated  bool
	brokersErr        error
	agents            []hubclient.Agent
	agentsTruncated   bool
	agentsErr         error
	projects          []hubclient.Project
	projectsTruncated bool
	projectsErr       error
	hubLegacySections []string
	hubSettingsErr    error
}

// checkDoctorBrokerMigrationReadiness runs the host-side and (when connected
// to a Hub) Hub/fleet-side pre-cutover migration readiness check for flat
// Runtime Brokers.
func checkDoctorBrokerMigrationReadiness(hubEP string, hubConnected bool, client hubclient.Client, inv *doctorHubInventory) scionruntime.CheckResult {
	hostIn := collectDoctorBrokerMigrationHostInput()
	var hubIn brokerMigrationHubInput
	if hubEP != "" && hubConnected && client != nil {
		hubIn = collectDoctorBrokerMigrationHubInput(hubEP, client, inv)
	}
	return evaluateDoctorBrokerMigrationReadiness(hostIn, hubIn)
}

func collectDoctorBrokerMigrationHostInput() brokerMigrationHostInput {
	var in brokerMigrationHostInput
	in.instances, in.instancesErr = config.LoadRuntimeBrokerInstances("")
	in.settings, _, in.settingsErr = config.LoadGlobalSettings()
	in.configuredRuntimes, in.configuredKnown = config.ConfiguredRuntimeNames()

	if globalDir, err := config.GetGlobalDir(); err == nil && globalDir != "" {
		in.journal, in.journalErr = brokerconvert.LoadJournal(globalDir)
	}

	in.unlabeledContainers, in.dockerProbed, in.dockerProbeErr = probeDoctorDockerUnlabeledContainers()
	return in
}

// probeDoctorDockerUnlabeledContainers lists scion agent containers on the
// local Docker daemon (when available) and returns descriptions of containers
// missing the owner label (api.LabelRuntimeBrokerID) that would trigger
// ownership_unresolved on flat broker activation.
func probeDoctorDockerUnlabeledContainers() (unlabeled []string, probed bool, err error) {
	rt := scionruntime.NewDockerRuntime()
	if rt == nil {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	objects, listErr := rt.List(ctx, map[string]string{"scion.agent": "true"})
	if listErr != nil {
		// Docker daemon not installed or not running on this host; skip rather
		// than warning on non-Docker workstations.
		return nil, false, nil
	}
	for _, o := range objects {
		if strings.TrimSpace(o.Labels[api.LabelRuntimeBrokerID]) == "" {
			unlabeled = append(unlabeled, formatUnresolvedObject(o, o.Labels["scion.project_id"]))
		}
	}
	sort.Strings(unlabeled)
	return unlabeled, true, nil
}

func collectDoctorBrokerMigrationHubInput(hubEP string, client hubclient.Client, inv *doctorHubInventory) brokerMigrationHubInput {
	in := brokerMigrationHubInput{hubEP: hubEP, connected: true}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if inv != nil {
		in.brokers, in.brokersTruncated, in.brokersErr = inv.brokers, inv.brokersTruncated, inv.brokersErr
		in.agents, in.agentsTruncated, in.agentsErr = inv.agents, inv.agentsTruncated, inv.agentsErr
		in.projects, in.projectsTruncated, in.projectsErr = inv.projects, inv.projectsTruncated, inv.projectsErr
	} else {
		in.brokers, in.brokersTruncated, in.brokersErr = listAllDoctorBrokers(ctx, client)
		in.agents, in.agentsTruncated, in.agentsErr = listAllDoctorAgents(ctx, client)
		in.projects, in.projectsTruncated, in.projectsErr = listAllDoctorProjects(ctx, client)
	}

	srvCfg, err := client.AdminSettings().GetServerConfig(ctx)
	if err != nil {
		in.hubSettingsErr = err
	} else if srvCfg != nil {
		for _, section := range []string{"runtimes", "profiles"} {
			if raw, ok := srvCfg.Lookup(section); ok && isNonEmptyJSONObject(raw) {
				in.hubLegacySections = append(in.hubLegacySections, section)
			}
		}
	}
	return in
}

func isNonEmptyJSONObject(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	return len(m) > 0
}

func evaluateDoctorBrokerMigrationReadiness(hostIn brokerMigrationHostInput, hubIn brokerMigrationHubInput) scionruntime.CheckResult {
	var warnings []string
	var notes []string
	var remediations []string
	addRemedy := func(r string) {
		for _, existing := range remediations {
			if existing == r {
				return
			}
		}
		remediations = append(remediations, r)
	}

	// 1. Host-side settings.yaml hosted-profile config check.
	hasFlatInstances := len(hostIn.instances) > 0
	if hostIn.instancesErr != nil {
		warnings = append(warnings, fmt.Sprintf("host: could not load server.broker.instances (%v)", hostIn.instancesErr))
		addRemedy("Fix server.broker.instances (scion config validate)")
	}
	if hostIn.settingsErr != nil {
		warnings = append(warnings, fmt.Sprintf("host: could not load global settings.yaml (%v)", hostIn.settingsErr))
		addRemedy("Fix global settings.yaml (scion config validate)")
	}

	k8sConfigured := false
	for _, inst := range hostIn.instances {
		if inst.RuntimeTarget != nil && strings.EqualFold(inst.RuntimeTarget.Type, "kubernetes") {
			k8sConfigured = true
		}
	}

	if hostIn.settings != nil {
		isConfiguredRuntime := func(name string) bool {
			return !hostIn.configuredKnown || hostIn.configuredRuntimes[name]
		}
		var customRuntimes []string
		for name, rt := range hostIn.settings.Runtimes {
			if config.IsKubernetesRuntimeEntry(name, rt) && isConfiguredRuntime(name) {
				k8sConfigured = true
			}
			if isConfiguredRuntime(name) {
				customRuntimes = append(customRuntimes, name)
			}
		}
		var nonDefaultProfiles []string
		for name, p := range hostIn.settings.Profiles {
			if rt, ok := hostIn.settings.Runtimes[p.Runtime]; ok && config.IsKubernetesRuntimeEntry(p.Runtime, rt) && !config.IsShippedDefaultProfile(name, p) {
				k8sConfigured = true
			}
			if !config.IsShippedDefaultProfile(name, p) {
				nonDefaultProfiles = append(nonDefaultProfiles, name)
			}
		}

		if !hasFlatInstances {
			var legacyParts []string
			if strings.TrimSpace(hostIn.settings.ActiveProfile) != "" {
				legacyParts = append(legacyParts, fmt.Sprintf("active_profile=%q", hostIn.settings.ActiveProfile))
			}
			if len(nonDefaultProfiles) > 0 {
				sort.Strings(nonDefaultProfiles)
				legacyParts = append(legacyParts, fmt.Sprintf("%d non-default profile(s)", len(nonDefaultProfiles)))
			}
			if len(customRuntimes) > 0 {
				sort.Strings(customRuntimes)
				legacyParts = append(legacyParts, fmt.Sprintf("%d runtime entry(ies)", len(customRuntimes)))
			}
			if len(legacyParts) > 0 {
				warnings = append(warnings, fmt.Sprintf("host: unconverted hosted-profile config in global settings.yaml (%s) without server.broker.instances", strings.Join(legacyParts, ", ")))
				addRemedy("Run 'scion runtime-broker convert --plan' to plan flat Runtime Broker conversion on this host")
			}
		}
	}

	// 2. Host-side uncommitted/in-progress brokerconvert journal check.
	if hostIn.journalErr != nil {
		warnings = append(warnings, fmt.Sprintf("host: unreadable broker conversion journal (%v)", hostIn.journalErr))
		addRemedy("Inspect conversion state with 'scion runtime-broker convert --status'")
	} else if hostIn.journal != nil && hostIn.journal.State != brokerconvert.JournalApplied && hostIn.journal.State != brokerconvert.JournalRolledBack {
		warnings = append(warnings, fmt.Sprintf("host: in-progress broker conversion journal detected (state=%s, run=%s)", hostIn.journal.State, hostIn.journal.RunID))
		addRemedy("Complete or roll back the in-progress conversion with 'scion runtime-broker convert --status' / '--apply' / '--rollback'")
	}

	// 3. Host-side Docker unlabeled/legacy containers check (ptone/scion#5621).
	if hostIn.dockerProbeErr != nil {
		warnings = append(warnings, fmt.Sprintf("host: could not inspect Docker execution scope (%v)", hostIn.dockerProbeErr))
	} else if len(hostIn.unlabeledContainers) > 0 {
		warnings = append(warnings, fmt.Sprintf("host: %d legacy/unlabeled Docker container(s) on execution scope would trigger ownership_unresolved (%s)",
			len(hostIn.unlabeledContainers), formatUnresolvedList(hostIn.unlabeledContainers, 5)))
		addRemedy("Drain legacy agents via 'scion agent reincarnate --broker <target>' and run 'scion runtime-broker convert --plan' before activating flat instances")
	}

	// 4. Kubernetes FilesAbsent parity note (ptone/scion#5778).
	if k8sConfigured {
		notes = append(notes, doctorMigrationK8sFilesAbsentNote)
	}

	// 5. Hub / fleet-side checks (when connected to a Hub).
	hubPermissionLimited := false
	if hubIn.connected {
		legacyBrokerIDs := make(map[string]struct{})
		if hubIn.brokersErr != nil {
			if isDoctorForbidden(hubIn.brokersErr) {
				hubPermissionLimited = true
			} else {
				warnings = append(warnings, fmt.Sprintf("hub: could not list runtime brokers (%s)", doctorHubError(hubIn.hubEP, hubIn.brokersErr)))
			}
		} else {
			onlineLegacy, offlineLegacy := 0, 0
			for _, b := range hubIn.brokers {
				if b.RuntimeTarget == nil {
					legacyBrokerIDs[b.ID] = struct{}{}
					if strings.EqualFold(b.Status, store.BrokerStatusOnline) {
						onlineLegacy++
					} else {
						offlineLegacy++
					}
				}
			}
			totalLegacy := onlineLegacy + offlineLegacy
			if totalLegacy > 0 {
				warnings = append(warnings, fmt.Sprintf("hub: %d legacy Runtime Broker(s) remaining (%d online, %d offline)", totalLegacy, onlineLegacy, offlineLegacy))
				addRemedy("Run 'scion runtime-broker convert --plan' on each legacy Runtime Broker host")
			}
			if hubIn.brokersTruncated {
				warnings = append(warnings, "hub: runtime broker list was truncated; counts may be incomplete")
			}
		}

		if hubIn.agentsErr != nil {
			if isDoctorForbidden(hubIn.agentsErr) {
				hubPermissionLimited = true
			} else {
				warnings = append(warnings, fmt.Sprintf("hub: could not list agents (%s)", doctorHubError(hubIn.hubEP, hubIn.agentsErr)))
			}
		} else if len(legacyBrokerIDs) > 0 {
			unpinnedActive := 0
			for _, a := range hubIn.agents {
				if a.PinnedRuntimeTarget != nil {
					continue
				}
				if _, onLegacy := legacyBrokerIDs[a.RuntimeBrokerID]; !onLegacy {
					continue
				}
				if isMigrationActivePhase(a.Phase) {
					unpinnedActive++
				}
			}
			if unpinnedActive > 0 {
				warnings = append(warnings, fmt.Sprintf("hub: %d unpinned active agent(s) still assigned to legacy Runtime Broker(s)", unpinnedActive))
				addRemedy("Drain unpinned agents onto flat Runtime Brokers via 'scion agent reincarnate --broker <target>'")
			}
			if hubIn.agentsTruncated {
				warnings = append(warnings, "hub: agent list was truncated; unpinned agent count may be incomplete")
			}
		}

		if hubIn.projectsErr != nil {
			if isDoctorForbidden(hubIn.projectsErr) {
				hubPermissionLimited = true
			} else {
				warnings = append(warnings, fmt.Sprintf("hub: could not list projects (%s)", doctorHubError(hubIn.hubEP, hubIn.projectsErr)))
			}
		} else {
			activeProfileCount := 0
			saByProfileCount := 0
			for _, p := range hubIn.projects {
				if strings.TrimSpace(p.Annotations[store.AnnotationProjectActiveProfile]) != "" {
					activeProfileCount++
				}
				if strings.TrimSpace(p.Annotations[store.AnnotationProjectDefaultGCPIdentitySAIDByProfile]) != "" {
					saByProfileCount++
				}
			}
			if activeProfileCount > 0 || saByProfileCount > 0 {
				warnings = append(warnings, fmt.Sprintf("hub: residual legacy project annotations (%d with %s, %d with %s)",
					activeProfileCount, store.AnnotationProjectActiveProfile,
					saByProfileCount, store.AnnotationProjectDefaultGCPIdentitySAIDByProfile))
				addRemedy("Migrate project profile settings to per-broker defaults before Phase 5 retirement")
			}
			if hubIn.projectsTruncated {
				warnings = append(warnings, "hub: project list was truncated; legacy project annotation counts may be incomplete")
			}
		}

		if hubIn.hubSettingsErr != nil {
			if isDoctorForbidden(hubIn.hubSettingsErr) {
				hubPermissionLimited = true
			} else {
				warnings = append(warnings, fmt.Sprintf("hub: could not read hub_settings (%s)", doctorHubError(hubIn.hubEP, hubIn.hubSettingsErr)))
			}
		} else if len(hubIn.hubLegacySections) > 0 {
			sort.Strings(hubIn.hubLegacySections)
			warnings = append(warnings, fmt.Sprintf("hub: legacy hub_settings section(s) present (%s)", strings.Join(hubIn.hubLegacySections, ", ")))
			addRemedy("Migrate hub_settings runtimes/profiles to per-instance server.broker.instances configuration")
		}
	}

	if len(warnings) > 0 {
		msg := strings.Join(warnings, "; ")
		if len(notes) > 0 {
			msg += "; " + strings.Join(notes, "; ")
		}
		remedy := strings.Join(remediations, "; ")
		if remedy == "" {
			remedy = doctorMigrationDefaultRemediation
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerMigrationCheckName,
			Status:      "warn",
			Message:     msg,
			Remediation: remedy,
		}
	}

	msg := "Host is ready for flat Runtime Broker cutover (no legacy host config, in-progress journal, or unlabeled Docker containers detected)"
	if hubIn.connected {
		if hubPermissionLimited {
			msg = "Host is ready for flat Runtime Broker cutover (Hub fleet check incomplete: insufficient permissions to list all Hub resources)"
		} else {
			msg = "Host and Hub fleet are ready for flat Runtime Broker cutover (0 legacy brokers, 0 unpinned legacy agents, no residual legacy config)"
		}
	}
	if len(notes) > 0 {
		msg += "; " + strings.Join(notes, "; ")
	}
	return scionruntime.CheckResult{
		Name:    doctorBrokerMigrationCheckName,
		Status:  "pass",
		Message: msg,
	}
}

// isMigrationActivePhase reports whether an agent phase represents an active
// (non-terminal/resting) agent for migration drain counting.
func isMigrationActivePhase(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case string(state.PhaseStopped), string(state.PhaseSuspended), string(state.PhaseError), string(state.PhaseHalted):
		return false
	default:
		return true
	}
}

// brokerMigrationReadinessPreflightCheck returns the read-only Hub database
// pre-cutover migration readiness check wired into `scion server preflight`.
// In Phases 3-4 all findings are emitted at SeverityWarn so rebuilds/startups
// are never blocked; Phase 6 will promote remaining legacy rows to SeverityBlock.
func brokerMigrationReadinessPreflightCheck(q *ent.Client) preflight.Check {
	return preflight.Check{
		Name:    brokerMigrationPreflightCheckName,
		Timeout: brokerMigrationPreflightTimeout,
		Run: func(ctx context.Context, _ preflight.Env) ([]preflight.Finding, error) {
			queryCtx, cancel := context.WithTimeout(ctx, brokerMigrationPreflightQueryTimeout)
			defer cancel()
			findings, err := runBrokerMigrationReadinessPreflight(queryCtx, q)
			if err != nil {
				return []preflight.Finding{{
					Code:        brokerMigrationPreflightCheckName + ".unavailable",
					Severity:    preflight.SeverityWarn,
					Message:     fmt.Sprintf("migration readiness preflight check could not complete: %v", err),
					Remediation: "Run 'scion doctor' or inspect Hub database health before cutover",
				}}, nil
			}
			return findings, nil
		},
	}
}

func runBrokerMigrationReadinessPreflight(ctx context.Context, q *ent.Client) ([]preflight.Finding, error) {
	if q == nil {
		return nil, nil
	}
	var findings []preflight.Finding

	// 1. Legacy Runtime Brokers (runtime_target_id IS NULL or empty), split online vs offline.
	brokers, err := q.RuntimeBroker.Query().
		Select(runtimebroker.FieldID, runtimebroker.FieldSlug, runtimebroker.FieldStatus, runtimebroker.FieldRuntimeTargetID).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("querying runtime brokers: %w", err)
	}
	var legacyBrokerIDList []string
	var legacySubjects []string
	onlineLegacy, offlineLegacy := 0, 0
	for _, b := range brokers {
		if b.RuntimeTargetID != nil && *b.RuntimeTargetID != "" {
			continue
		}
		idStr := b.ID.String()
		legacyBrokerIDList = append(legacyBrokerIDList, idStr)
		subj := b.Slug
		if subj == "" {
			subj = idStr
		}
		legacySubjects = append(legacySubjects, subj)
		if strings.EqualFold(b.Status, store.BrokerStatusOnline) {
			onlineLegacy++
		} else {
			offlineLegacy++
		}
	}
	if len(legacyBrokerIDList) > 0 {
		sort.Strings(legacySubjects)
		findings = append(findings, preflight.Finding{
			Code:        brokerMigrationPreflightCheckName + ".legacy_brokers",
			Severity:    preflight.SeverityWarn,
			Message:     fmt.Sprintf("%d legacy Runtime Broker(s) remain without runtime_target_id (%d online, %d offline)", len(legacyBrokerIDList), onlineLegacy, offlineLegacy),
			Remediation: "Run 'scion runtime-broker convert --plan' on each legacy Runtime Broker host",
			Subjects:    legacySubjects,
			Data: map[string]any{
				"total":   len(legacyBrokerIDList),
				"online":  onlineLegacy,
				"offline": offlineLegacy,
			},
		})
	}

	// 2. Unpinned active agents still assigned to legacy brokers.
	if len(legacyBrokerIDList) > 0 {
		agents, err := q.Agent.Query().
			Where(
				entagent.DeletedAtIsNil(),
				entagent.RuntimeBrokerIDIn(legacyBrokerIDList...),
				entagent.PhaseNotIn(
					string(state.PhaseStopped),
					string(state.PhaseSuspended),
					string(state.PhaseError),
					string(state.PhaseHalted),
				),
				entagent.Or(
					entagent.PinnedRuntimeTargetIDIsNil(),
					entagent.PinnedRuntimeTargetIDEQ(""),
				),
			).
			Select(entagent.FieldSlug).
			All(ctx)
		if err != nil {
			return nil, fmt.Errorf("querying agents: %w", err)
		}
		agentSubjects := make([]string, 0, len(agents))
		for _, a := range agents {
			agentSubjects = append(agentSubjects, a.Slug)
		}
		if len(agentSubjects) > 0 {
			sort.Strings(agentSubjects)
			findings = append(findings, preflight.Finding{
				Code:        brokerMigrationPreflightCheckName + ".unpinned_legacy_agents",
				Severity:    preflight.SeverityWarn,
				Message:     fmt.Sprintf("%d unpinned active agent(s) are still assigned to legacy Runtime Broker(s)", len(agentSubjects)),
				Remediation: "Drain unpinned agents onto flat Runtime Brokers via 'scion agent reincarnate --broker <target>'",
				Subjects:    agentSubjects,
				Data: map[string]any{
					"count": len(agentSubjects),
				},
			})
		}
	}

	// 3. Residual legacy project annotations.
	projects, err := q.Project.Query().
		Select(project.FieldSlug, project.FieldAnnotations).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("querying projects: %w", err)
	}
	var projectSubjects []string
	activeProfileCount, saByProfileCount := 0, 0
	for _, p := range projects {
		hasActive := strings.TrimSpace(p.Annotations[store.AnnotationProjectActiveProfile]) != ""
		hasSA := strings.TrimSpace(p.Annotations[store.AnnotationProjectDefaultGCPIdentitySAIDByProfile]) != ""
		if hasActive {
			activeProfileCount++
		}
		if hasSA {
			saByProfileCount++
		}
		if hasActive || hasSA {
			projectSubjects = append(projectSubjects, p.Slug)
		}
	}
	if len(projectSubjects) > 0 {
		sort.Strings(projectSubjects)
		findings = append(findings, preflight.Finding{
			Code:     brokerMigrationPreflightCheckName + ".legacy_project_annotations",
			Severity: preflight.SeverityWarn,
			Message: fmt.Sprintf("%d project(s) carry residual legacy profile annotations (%d with %s, %d with %s)",
				len(projectSubjects), activeProfileCount, store.AnnotationProjectActiveProfile,
				saByProfileCount, store.AnnotationProjectDefaultGCPIdentitySAIDByProfile),
			Remediation: "Migrate project profile settings to per-broker defaults before Phase 5 retirement",
			Subjects:    projectSubjects,
			Data: map[string]any{
				"activeProfile": activeProfileCount,
				"saByProfile":   saByProfileCount,
			},
		})
	}

	// 4. Residual hub_settings runtimes/profiles sections.
	var settingRows []struct {
		Section string `sql:"section"`
		Value   []byte `sql:"value"`
	}
	if err := q.HubSetting.Query().
		Where(hubsetting.SectionIn("runtimes", "profiles")).
		Select(hubsetting.FieldSection, hubsetting.FieldValue).
		Scan(ctx, &settingRows); err != nil {
		return nil, fmt.Errorf("querying hub_settings: %w", err)
	}
	var legacySections []string
	for _, row := range settingRows {
		if isNonEmptyJSONObject(json.RawMessage(row.Value)) {
			legacySections = append(legacySections, row.Section)
		}
	}
	if len(legacySections) > 0 {
		sort.Strings(legacySections)
		findings = append(findings, preflight.Finding{
			Code:        brokerMigrationPreflightCheckName + ".legacy_hub_settings",
			Severity:    preflight.SeverityWarn,
			Message:     fmt.Sprintf("hub_settings still contains legacy section(s): %s", strings.Join(legacySections, ", ")),
			Remediation: "Migrate hub_settings runtimes/profiles to per-instance server.broker.instances configuration",
			Subjects:    legacySections,
		})
	}

	return findings, nil
}
