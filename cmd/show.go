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
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/spf13/cobra"
)

var showCmd = &cobra.Command{
	Use:   "show <agent>",
	Short: "Show details for a single agent",
	Long: `Show detailed status, configuration, capabilities, and metadata for a single agent.

Displays lifecycle phase and activity (including exit, suspend, and stall reasons),
template, resolved harness, resume support, broker, runtime, authority state,
GCP identity, and labels.

Examples:
  scion show my-agent
  scion show my-agent --format json
  scion show my-agent --json
  scion show my-agent --project my-project`,
	Args:              cobra.ExactArgs(1),
	ValidArgsFunction: getAgentNames,
	RunE:              runShow,
}

func init() {
	rootCmd.AddCommand(showCmd)
}

func runShow(cmd *cobra.Command, args []string) error {
	agentName := api.Slugify(args[0])
	if agentName == "" {
		return asUsageError(fmt.Errorf("agent name must not be empty"))
	}

	hubCtx, err := requireHub(projectPath)
	if err != nil {
		return err
	}

	parentCtx := cmd.Context()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()

	jsonOut := isJSONOutput() || rootOptions(cmd).JSONOutput()
	return showAgentViaHub(ctx, cmd.OutOrStdout(), hubCtx, agentName, jsonOut)
}

func showAgentViaHub(ctx context.Context, out io.Writer, hubCtx *HubContext, agentName string, jsonOut bool) error {
	if !jsonOut {
		PrintUsingHub(hubCtx.Endpoint)
	}

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	agent, err := hubCtx.Client.ProjectAgents(projectID).Get(ctx, agentName)
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to get agent %q: %w", agentName, err))
	}
	if agent == nil {
		return fmt.Errorf("agent %q not found", agentName)
	}

	info := hubAgentToAgentInfo(*agent)
	info.Template = config.FriendlyTemplateName(info.Template)

	showAuthority := cliShowsAgentAuthority(resolveMode())
	if !showAuthority {
		info.Authority = nil
	}

	enriched := []api.AgentInfo{info}
	enrichAgentsClientSide(ctx, hubCtx.Client, enriched)
	fillGCPIdentityDisplayNames(ctx, hubCtx.Client, enriched)
	info = enriched[0]

	if jsonOut {
		return writeJSONTo(out, info)
	}
	return printAgentShowText(out, info, showAuthority)
}

func printAgentShowText(w io.Writer, info api.AgentInfo, showAuthority bool) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)

	name := info.Slug
	if name == "" {
		name = info.Name
	} else if info.Name != "" && info.Name != info.Slug {
		name = fmt.Sprintf("%s (%s)", info.Slug, info.Name)
	}
	_, _ = fmt.Fprintf(tw, "Agent:\t%s\n", name)
	if info.ID != "" {
		_, _ = fmt.Fprintf(tw, "ID:\t%s\n", info.ID)
	}
	if project := formatShowProject(info); project != "" {
		_, _ = fmt.Fprintf(tw, "Project:\t%s\n", project)
	}

	_, _ = fmt.Fprintf(tw, "Phase:\t%s\n", formatShowPhase(info))
	if info.ExitCode != nil {
		_, _ = fmt.Fprintf(tw, "Exit Code:\t%d\n", *info.ExitCode)
	}
	if info.SuspendPolicy != "" {
		_, _ = fmt.Fprintf(tw, "Suspend Policy:\t%s\n", info.SuspendPolicy)
	}
	if del := formatShowDeletion(info); del != "" {
		_, _ = fmt.Fprintf(tw, "Deletion:\t%s\n", del)
	}
	if act := formatShowActivity(info); act != "" {
		_, _ = fmt.Fprintf(tw, "Activity:\t%s\n", act)
	}
	if info.Detail != nil && info.Detail.Message != "" {
		_, _ = fmt.Fprintf(tw, "Message:\t%s\n", safeTableCell(info.Detail.Message))
	}
	if info.ContainerStatus != "" {
		_, _ = fmt.Fprintf(tw, "Container:\t%s\n", info.ContainerStatus)
	}

	tmpl := info.Template
	if tmpl == "" {
		tmpl = "-"
	}
	_, _ = fmt.Fprintf(tw, "Template:\t%s\n", tmpl)
	if info.HarnessConfig != "" {
		_, _ = fmt.Fprintf(tw, "Harness Config:\t%s\n", info.HarnessConfig)
	}
	harness := info.ResolvedHarness
	if harness == "" {
		harness = info.Harness
	}
	if harness == "" {
		harness = "-"
	}
	_, _ = fmt.Fprintf(tw, "Harness:\t%s\n", harness)
	_, _ = fmt.Fprintf(tw, "Resume:\t%s\n", formatShowResume(info.HarnessCapabilities))
	if info.Model != "" {
		_, _ = fmt.Fprintf(tw, "Model:\t%s\n", info.Model)
	}
	if info.Image != "" {
		_, _ = fmt.Fprintf(tw, "Image:\t%s\n", info.Image)
	}
	if info.ReportedImageDigest != "" {
		_, _ = fmt.Fprintf(tw, "Image Digest:\t%s\n", safeTableCell(info.ReportedImageDigest))
	}
	if build := formatShowReportedImageBuild(info.ReportedRuntime); build != "" {
		_, _ = fmt.Fprintf(tw, "Image Build:\t%s\n", safeTableCell(build))
	}
	if info.ReportedRuntime != nil && info.ReportedRuntime.SciontoolVersion != "" {
		_, _ = fmt.Fprintf(tw, "Sciontool:\t%s\n", safeTableCell(info.ReportedRuntime.SciontoolVersion))
	}
	if info.Generation > 0 {
		_, _ = fmt.Fprintf(tw, "Generation:\t%d\n", info.Generation)
	}

	_, _ = fmt.Fprintf(tw, "Broker:\t%s\n", formatShowBroker(info))
	_, _ = fmt.Fprintf(tw, "Runtime:\t%s\n", formatShowRuntime(info))
	if info.Profile != "" {
		_, _ = fmt.Fprintf(tw, "Profile:\t%s\n", info.Profile)
	}

	if showAuthority {
		if auth := formatShowAuthority(info.Authority); auth != "" {
			_, _ = fmt.Fprintf(tw, "Authority:\t%s\n", auth)
		}
	}
	_, _ = fmt.Fprintf(tw, "GCP Identity:\t%s\n", formatGCPIdentity(info.GCPIdentity))

	labelsStr := "(none)"
	if len(info.Labels) > 0 {
		labelsStr = formatLabelsSorted(info.Labels)
	}
	_, _ = fmt.Fprintf(tw, "Labels:\t%s\n", labelsStr)

	if info.TaskSummary != "" {
		_, _ = fmt.Fprintf(tw, "Task:\t%s\n", safeTableCell(info.TaskSummary))
	}
	if !info.Created.IsZero() {
		_, _ = fmt.Fprintf(tw, "Created:\t%s\n", clitime.Format(info.Created, clitime.Full))
	}
	if !info.Updated.IsZero() {
		_, _ = fmt.Fprintf(tw, "Updated:\t%s\n", clitime.Format(info.Updated, clitime.Full))
	}
	actTime := info.LastActivityEvent
	if actTime.IsZero() {
		actTime = info.LastSeen
	}
	if !actTime.IsZero() {
		_, _ = fmt.Fprintf(tw, "Last Activity:\t%s (%s)\n", clitime.Format(actTime, clitime.Full), clitime.Ago(actTime))
	}

	if err := tw.Flush(); err != nil {
		return err
	}
	if len(info.StartupWarnings) > 0 {
		_, _ = fmt.Fprintln(w, "\nStartup Warnings:")
		for _, warn := range info.StartupWarnings {
			_, _ = fmt.Fprintf(w, "  - %s\n", safeTableCell(warn))
		}
	}
	return nil
}

func formatShowReportedImageBuild(rr *api.AgentReportedRuntime) string {
	if rr == nil {
		return ""
	}
	switch {
	case rr.ImageVersion != "" && rr.ImageRevision != "" && rr.ImageVersion != rr.ImageRevision:
		return fmt.Sprintf("%s (%s)", rr.ImageVersion, rr.ImageRevision)
	case rr.ImageVersion != "":
		return rr.ImageVersion
	case rr.ImageRevision != "":
		return rr.ImageRevision
	default:
		return ""
	}
}

func formatShowProject(info api.AgentInfo) string {
	if info.Project != "" {
		return info.Project
	}
	return info.ProjectID
}

func formatShowPhase(info api.AgentInfo) string {
	phase := info.Phase
	if phase == "" {
		phase = "unknown"
	}
	if phase == string(state.PhaseStopped) && state.Activity(info.Activity).IsTerminal() {
		phase = info.Activity
	}
	phase = exitReasonPhaseLabel(phase, info.ExitReason)
	phase = suspendedPhaseLabel(phase, info.SuspendReason)
	phase = provisionedPhaseLabel(phase, info.ProvisionedOnly)
	return phase
}

func formatShowDeletion(info api.AgentInfo) string {
	if info.DeletionState == "" {
		return ""
	}
	out := info.DeletionState
	if info.DeletionCode != "" {
		out += " (" + info.DeletionCode + ")"
	}
	if info.DeletionError != "" {
		out += ": " + safeTableCell(info.DeletionError)
	}
	return out
}

func formatShowActivity(info api.AgentInfo) string {
	if info.Activity == "" {
		return ""
	}
	label := state.Activity(info.Activity).DisplayLabel()
	if state.Activity(info.Activity) == state.ActivityStalled {
		if info.StallReason == "session_start_timeout" {
			label = "stalled (harness did not start session — check auth/logs)"
		} else if info.StalledFromActivity != "" {
			label = fmt.Sprintf("%s (was %s)", label, state.Activity(info.StalledFromActivity).DisplayLabel())
		}
	}
	return label
}

func formatShowResume(caps *api.HarnessAdvancedCapabilities) string {
	if caps == nil || caps.Resume.Support == "" {
		return "unknown"
	}
	val := string(caps.Resume.Support)
	if caps.Resume.Reason != "" {
		val += " (" + caps.Resume.Reason + ")"
	}
	return val
}

func formatShowBroker(info api.AgentInfo) string {
	switch {
	case info.RuntimeBrokerName != "" && info.RuntimeBrokerID != "" && info.RuntimeBrokerName != info.RuntimeBrokerID:
		return fmt.Sprintf("%s (%s)", info.RuntimeBrokerName, info.RuntimeBrokerID)
	case info.RuntimeBrokerName != "":
		return info.RuntimeBrokerName
	case info.RuntimeBrokerID != "":
		return info.RuntimeBrokerID
	default:
		return "-"
	}
}

func formatShowRuntime(info api.AgentInfo) string {
	if info.Runtime == "" {
		return "-"
	}
	if info.RuntimeState != "" && info.RuntimeState != info.Phase {
		return fmt.Sprintf("%s (%s)", info.Runtime, info.RuntimeState)
	}
	return info.Runtime
}

func formatShowAuthority(a *api.AgentAuthority) string {
	if a == nil || a.State == "" {
		return ""
	}
	if !a.Flagged() {
		return a.State
	}
	var parts []string
	if a.Cause != "" {
		cause := a.Cause
		if !knownAuthorityCauses[cause] {
			cause = "unknown"
		}
		parts = append(parts, cause)
	}
	if p := authorityPrincipalText(a.Principal); p != "" {
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return a.State
	}
	return fmt.Sprintf("%s (%s)", a.State, strings.Join(parts, ", "))
}
