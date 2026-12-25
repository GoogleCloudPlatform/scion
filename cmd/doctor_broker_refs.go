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
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const (
	doctorBrokerRefsCheckName = "broker-references"
	doctorBrokerRefPageSize   = 200
	doctorBrokerRefMaxPages   = 50
)

// doctorHubInventory caches the paginated Hub broker, agent, and project lists
// fetched once per doctor run so broker-references and
// broker-migration-readiness do not duplicate Hub list requests.
type doctorHubInventory struct {
	brokers           []hubclient.RuntimeBroker
	brokersTruncated  bool
	brokersErr        error
	agents            []hubclient.Agent
	agentsTruncated   bool
	agentsErr         error
	projects          []hubclient.Project
	projectsTruncated bool
	projectsErr       error
	serverConfig      *hubclient.ServerConfig
	serverConfigErr   error
}

func fetchDoctorHubInventory(client hubclient.Client) *doctorHubInventory {
	if client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	inv := &doctorHubInventory{}
	inv.brokers, inv.brokersTruncated, inv.brokersErr = listAllDoctorBrokers(ctx, client)
	inv.agents, inv.agentsTruncated, inv.agentsErr = listAllDoctorAgents(ctx, client)
	inv.projects, inv.projectsTruncated, inv.projectsErr = listAllDoctorProjects(ctx, client)
	inv.serverConfig, inv.serverConfigErr = client.AdminSettings().GetServerConfig(ctx)
	return inv
}

// checkDoctorBrokerReferences is a read-only Hub Health check that detects
// agents (runtime_broker_id), projects (default_runtime_broker_id), and hub
// settings (agent_defaults.default_runtime_broker) whose runtime broker
// reference points at a broker that is no longer registered, reporting each
// with a suggested remediation hint.
func checkDoctorBrokerReferences(hubEP string, hubConnected bool, client hubclient.Client) scionruntime.CheckResult {
	var inv *doctorHubInventory
	if hubEP != "" && hubConnected && client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		inv = &doctorHubInventory{}
		inv.brokers, inv.brokersTruncated, inv.brokersErr = listAllDoctorBrokers(ctx, client)
		if inv.brokersErr == nil && !inv.brokersTruncated {
			inv.agents, inv.agentsTruncated, inv.agentsErr = listAllDoctorAgents(ctx, client)
			if inv.agentsErr == nil {
				inv.projects, inv.projectsTruncated, inv.projectsErr = listAllDoctorProjects(ctx, client)
				if inv.projectsErr == nil {
					inv.serverConfig, inv.serverConfigErr = client.AdminSettings().GetServerConfig(ctx)
				}
			}
		}
	}
	return checkDoctorBrokerReferencesWithInventory(hubEP, hubConnected, client, inv)
}

func checkDoctorBrokerReferencesWithInventory(hubEP string, hubConnected bool, client hubclient.Client, inv *doctorHubInventory) scionruntime.CheckResult {
	switch {
	case hubEP == "":
		return scionruntime.CheckResult{
			Name:        doctorBrokerRefsCheckName,
			Status:      "skip",
			Message:     "No Hub endpoint configured",
			Remediation: "Set SCION_HUB_ENDPOINT or use --hub flag",
		}
	case !hubConnected:
		return scionruntime.CheckResult{
			Name:    doctorBrokerRefsCheckName,
			Status:  "skip",
			Message: "Skipped (Hub unreachable)",
		}
	case client == nil || inv == nil:
		return scionruntime.CheckResult{
			Name:    doctorBrokerRefsCheckName,
			Status:  "skip",
			Message: "Skipped (Hub client not available)",
		}
	}

	brokers, brokersTruncated, err := inv.brokers, inv.brokersTruncated, inv.brokersErr
	if err != nil {
		if isDoctorForbidden(err) {
			return scionruntime.CheckResult{
				Name:    doctorBrokerRefsCheckName,
				Status:  "skip",
				Message: "Skipped (insufficient permissions to list runtime brokers)",
			}
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerRefsCheckName,
			Status:      "warn",
			Message:     fmt.Sprintf("Failed to query runtime brokers: %s", doctorHubError(hubEP, err)),
			Remediation: "Check Hub server logs",
		}
	}
	if brokersTruncated {
		return scionruntime.CheckResult{
			Name:    doctorBrokerRefsCheckName,
			Status:  "warn",
			Message: fmt.Sprintf("Skipped orphan check: runtime broker list exceeded %d items; could not verify all broker references", len(brokers)),
		}
	}

	agents, agentsTruncated, err := inv.agents, inv.agentsTruncated, inv.agentsErr
	if err != nil {
		if isDoctorForbidden(err) {
			return scionruntime.CheckResult{
				Name:    doctorBrokerRefsCheckName,
				Status:  "skip",
				Message: "Skipped (insufficient permissions to list agents)",
			}
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerRefsCheckName,
			Status:      "warn",
			Message:     fmt.Sprintf("Failed to query agents: %s", doctorHubError(hubEP, err)),
			Remediation: "Check Hub server logs",
		}
	}

	projects, projectsTruncated, err := inv.projects, inv.projectsTruncated, inv.projectsErr
	if err != nil {
		if isDoctorForbidden(err) {
			return scionruntime.CheckResult{
				Name:    doctorBrokerRefsCheckName,
				Status:  "skip",
				Message: "Skipped (insufficient permissions to list projects)",
			}
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerRefsCheckName,
			Status:      "warn",
			Message:     fmt.Sprintf("Failed to query projects: %s", doctorHubError(hubEP, err)),
			Remediation: "Check Hub server logs",
		}
	}

	registeredBrokers := make(map[string]struct{}, len(brokers))
	for _, b := range brokers {
		if b.ID != "" {
			registeredBrokers[b.ID] = struct{}{}
		}
	}

	var agentFindings []string
	for _, a := range agents {
		if a.RuntimeBrokerID == "" {
			continue
		}
		if _, ok := registeredBrokers[a.RuntimeBrokerID]; ok {
			continue
		}
		label := doctorAgentLabel(a)
		deleteCmd := doctorOrphanAgentDeleteHint(a)
		agentFindings = append(agentFindings, fmt.Sprintf(
			"agent %s (runtime_broker_id=%s): broker is no longer registered — remove stale record with '%s' or re-register the broker",
			label, a.RuntimeBrokerID, deleteCmd,
		))
	}
	sort.Strings(agentFindings)

	var projectFindings []string
	for _, p := range projects {
		if p.DefaultRuntimeBrokerID == "" {
			continue
		}
		if _, ok := registeredBrokers[p.DefaultRuntimeBrokerID]; ok {
			continue
		}
		label := doctorProjectLabel(p)
		provideCmd := fmt.Sprintf("scion runtime-broker provide --broker <broker> --project %s --make-default", label)
		projectFindings = append(projectFindings, fmt.Sprintf(
			"project %s (default_runtime_broker_id=%s): broker is no longer registered — set a registered default broker with '%s'",
			label, p.DefaultRuntimeBrokerID, provideCmd,
		))
	}
	sort.Strings(projectFindings)

	var hubDefaultFinding string
	if inv.serverConfig != nil && inv.serverConfigErr == nil {
		if raw, ok := inv.serverConfig.Lookup("default_runtime_broker"); ok {
			var hubDefault string
			if err := json.Unmarshal(raw, &hubDefault); err == nil {
				hubDefault = strings.TrimSpace(hubDefault)
				if hubDefault != "" && !doctorBrokerMatchesRef(brokers, hubDefault) {
					hubDefaultFinding = fmt.Sprintf(
						"hub setting agent_defaults.default_runtime_broker=%s: broker is no longer registered — update with 'scion hub settings set default_runtime_broker <broker>' or clear with 'scion hub settings unset default_runtime_broker'",
						hubDefault,
					)
				}
			}
		}
	}

	findings := make([]string, 0, len(projectFindings)+len(agentFindings)+1)
	if hubDefaultFinding != "" {
		findings = append(findings, hubDefaultFinding)
	}
	findings = append(findings, projectFindings...)
	findings = append(findings, agentFindings...)

	truncatedNote := ""
	if agentsTruncated || projectsTruncated {
		truncatedNote = " (scan truncated)"
	}

	if len(findings) == 0 {
		if truncatedNote != "" {
			return scionruntime.CheckResult{
				Name:   doctorBrokerRefsCheckName,
				Status: "warn",
				Message: fmt.Sprintf("No orphaned broker references found in scanned records (%d agent(s), %d project(s) checked against %d registered broker(s))%s",
					len(agents), len(projects), len(registeredBrokers), truncatedNote),
			}
		}
		return scionruntime.CheckResult{
			Name:   doctorBrokerRefsCheckName,
			Status: "pass",
			Message: fmt.Sprintf("No orphaned broker references (%d agent(s), %d project(s) checked against %d registered broker(s))",
				len(agents), len(projects), len(registeredBrokers)),
		}
	}

	if hubDefaultFinding != "" {
		return scionruntime.CheckResult{
			Name:   doctorBrokerRefsCheckName,
			Status: "warn",
			Message: fmt.Sprintf("%d orphaned broker reference(s) (%d agent(s), %d project(s), 1 hub setting)%s:\n    %s",
				len(findings), len(agentFindings), len(projectFindings), truncatedNote, strings.Join(findings, "\n    ")),
			Remediation: "Clear or update the hub default broker with 'scion hub settings unset default_runtime_broker' (or 'scion hub settings set default_runtime_broker <broker>'), update affected projects with 'scion runtime-broker provide --broker <broker> --project <project> --make-default', and remove or recreate orphaned agents with 'scion delete --force <agent>'",
		}
	}

	return scionruntime.CheckResult{
		Name:   doctorBrokerRefsCheckName,
		Status: "warn",
		Message: fmt.Sprintf("%d orphaned broker reference(s) (%d agent(s), %d project(s))%s:\n    %s",
			len(findings), len(agentFindings), len(projectFindings), truncatedNote, strings.Join(findings, "\n    ")),
		Remediation: "Update affected projects with 'scion runtime-broker provide --broker <broker> --project <project> --make-default' and remove or recreate orphaned agents with 'scion delete --force <agent>'",
	}
}

func doctorBrokerMatchesRef(brokers []hubclient.RuntimeBroker, ref string) bool {
	for _, b := range brokers {
		if b.ID == ref ||
			(b.Name != "" && strings.EqualFold(b.Name, ref)) ||
			(b.Slug != "" && strings.EqualFold(b.Slug, ref)) {
			return true
		}
	}
	return false
}

func listAllDoctorBrokers(ctx context.Context, client hubclient.Client) ([]hubclient.RuntimeBroker, bool, error) {
	var all []hubclient.RuntimeBroker
	cursor := ""
	for page := 0; page < doctorBrokerRefMaxPages; page++ {
		resp, err := client.RuntimeBrokers().List(ctx, &hubclient.ListBrokersOptions{
			Page: apiclient.PageOptions{Limit: doctorBrokerRefPageSize, Cursor: cursor},
		})
		if err != nil {
			return nil, false, err
		}
		all = append(all, resp.Brokers...)
		if !resp.Page.HasMore() || resp.Page.NextCursor == cursor {
			return all, false, nil
		}
		cursor = resp.Page.NextCursor
	}
	return all, true, nil
}

func listAllDoctorAgents(ctx context.Context, client hubclient.Client) ([]hubclient.Agent, bool, error) {
	var all []hubclient.Agent
	cursor := ""
	for page := 0; page < doctorBrokerRefMaxPages; page++ {
		resp, err := client.Agents().List(ctx, &hubclient.ListAgentsOptions{
			Page: apiclient.PageOptions{Limit: doctorBrokerRefPageSize, Cursor: cursor},
		})
		if err != nil {
			return nil, false, err
		}
		all = append(all, resp.Agents...)
		if !resp.Page.HasMore() || resp.Page.NextCursor == cursor {
			return all, false, nil
		}
		cursor = resp.Page.NextCursor
	}
	return all, true, nil
}

func listAllDoctorProjects(ctx context.Context, client hubclient.Client) ([]hubclient.Project, bool, error) {
	var all []hubclient.Project
	cursor := ""
	for page := 0; page < doctorBrokerRefMaxPages; page++ {
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Page: apiclient.PageOptions{Limit: doctorBrokerRefPageSize, Cursor: cursor},
		})
		if err != nil {
			return nil, false, err
		}
		all = append(all, resp.Projects...)
		if !resp.Page.HasMore() || resp.Page.NextCursor == cursor {
			return all, false, nil
		}
		cursor = resp.Page.NextCursor
	}
	return all, true, nil
}

func isDoctorForbidden(err error) bool {
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden
}

func doctorAgentLabel(a hubclient.Agent) string {
	name := a.Name
	if name == "" {
		name = a.Slug
	}
	if name == "" {
		name = a.ID
	}
	if a.ProjectSlug != "" {
		return a.ProjectSlug + "/" + name
	}
	return name
}

func doctorOrphanAgentDeleteHint(a hubclient.Agent) string {
	target := a.Slug
	if target == "" {
		target = a.Name
	}
	if target == "" {
		target = a.ID
	}
	if a.ProjectSlug != "" {
		return fmt.Sprintf("scion delete --force --project %s %s", a.ProjectSlug, target)
	}
	return fmt.Sprintf("scion delete --force %s", target)
}

func doctorProjectLabel(p hubclient.Project) string {
	if p.Slug != "" {
		return p.Slug
	}
	if p.Name != "" {
		return p.Name
	}
	return p.ID
}
