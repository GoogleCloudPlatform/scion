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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const errMsgRuleProposalsExperimentRequired = "rule proposals require the hub.rule_proposals experiment to be enabled on the Hub"

var (
	ruleProposalsHubContextFn = triggerHubContext

	ruleProposalApproveStdinIsTerminal = func() bool {
		return term.IsTerminal(int(os.Stdin.Fd()))
	}
	ruleProposalApproveStdoutIsTerminal = func() bool {
		return term.IsTerminal(int(os.Stdout.Fd()))
	}
	ruleProposalApproveStdin io.Reader = os.Stdin
)

var ruleCmd = &cobra.Command{
	Use:   "rule",
	Short: "Manage rule authoring proposals",
	Long:  `Inspect and act on pending and historical rule authoring proposals for the current project.`,
}

func init() {
	ruleCmd.AddCommand(newRuleProposalsCmd())
	rootCmd.AddCommand(ruleCmd)
}

func newRuleProposalsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "proposals",
		Aliases: []string{"proposal"},
		Short:   "List, inspect, approve, reject, or withdraw rule proposals",
		Long: `List, inspect, approve, reject, or withdraw rule authoring proposals for the current project.

Proposals are shown alongside (never inside) active trigger lists. Requires the
hub.rule_proposals experiment to be enabled on the Hub.

Commands:
  scion rule proposals list [--status <status|all>] [--pending] [--target <id>] [--mine] [--json]
  scion rule proposals show <id> [--json]
  scion rule proposals approve <id> [--content-digest <sha256>] [--base-revision <rev>] [--json]  (human)
  scion rule proposals reject <id> [--reason <text>] [--json]                                     (human)
  scion rule proposals withdraw <id> [--reason <text>] [--json]                                   (agent)`,
	}
	cmd.AddCommand(
		newRuleProposalsListCmd(),
		newRuleProposalsShowCmd(),
		newRuleProposalsApproveCmd(),
		newRuleProposalsRejectCmd(),
		newRuleProposalsWithdrawCmd(),
	)
	return cmd
}

func newRuleProposalsListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List rule proposals for the current project",
		Long: `List rule proposals for the current project (defaults to pending proposals).

In agent mode, the Hub automatically scopes results to proposals submitted by
the calling agent.`,
		Args: cobra.NoArgs,
		RunE: runRuleProposalsList,
	}
	cmd.Flags().String("status", "pending", "Filter by status (pending, approved, rejected, withdrawn, stale, expired, all)")
	cmd.Flags().Bool("pending", false, "Shorthand for --status pending")
	cmd.Flags().String("target", "", "Filter by target trigger ID")
	cmd.Flags().Bool("mine", false, "List only proposals submitted by the calling agent (agent mode)")
	cmd.Flags().Int("limit", 0, "Maximum number of proposals to return")
	cmd.Flags().String("cursor", "", "Pagination cursor from a previous list call")
	cmd.Flags().Bool("json", false, "Output in JSON format")
	return cmd
}

func newRuleProposalsShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "show <id>",
		Aliases: []string{"get"},
		Short:   "Show details of a rule proposal",
		Args:    cobra.ExactArgs(1),
		RunE:    runRuleProposalsShow,
	}
	cmd.Flags().Bool("json", false, "Output in JSON format")
	return cmd
}

func newRuleProposalsApproveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approve <id>",
		Short: "Approve a pending rule proposal (human users only)",
		Long: `Review and atomically approve a pending rule proposal (human users only).

On an interactive terminal when --content-digest is omitted, fetches and
displays the proposal's summary, diff, content digest, and base revision, then
prompts for [y/N] confirmation. Non-interactively, --content-digest <sha256> is
required so approval binds the exact reviewed content.`,
		Args: cobra.ExactArgs(1),
		RunE: runRuleProposalsApprove,
	}
	cmd.Flags().String("content-digest", "", "Expected SHA-256 content digest of the proposal being approved")
	cmd.Flags().Int64("base-revision", 0, "Expected target base revision (for existing-target proposals)")
	cmd.Flags().Bool("json", false, "Output in JSON format")
	return cmd
}

func newRuleProposalsRejectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reject <id>",
		Short: "Reject a pending rule proposal (human users only)",
		Args:  cobra.ExactArgs(1),
		RunE:  runRuleProposalsReject,
	}
	cmd.Flags().String("reason", "", "Optional reason for rejecting the proposal")
	cmd.Flags().Bool("json", false, "Output in JSON format")
	return cmd
}

func newRuleProposalsWithdrawCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "withdraw <id>",
		Short: "Withdraw a pending rule proposal you submitted (proposing agent only)",
		Args:  cobra.ExactArgs(1),
		RunE:  runRuleProposalsWithdraw,
	}
	cmd.Flags().String("reason", "", "Optional reason for withdrawing the proposal")
	cmd.Flags().Bool("json", false, "Output in JSON format")
	return cmd
}

func ruleProposalsWantJSON(cmd *cobra.Command) bool {
	if isJSONOutput() {
		return true
	}
	if cmd == nil {
		return false
	}
	v, err := cmd.Flags().GetBool("json")
	return err == nil && v
}

func formatRuleProposalAPIError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	msg := strings.TrimSpace(apiErr.Message)
	if apiErr.Code == "experiment_disabled" {
		exp, _ := apiErr.Details["experiment"].(string)
		if exp == "" || exp == "hub.rule_proposals" {
			return errors.New(errMsgRuleProposalsExperimentRequired)
		}
		return err
	}
	if apiErr.StatusCode == http.StatusNotFound && strings.EqualFold(msg, "route not found") {
		return errors.New(errMsgRuleProposalsExperimentRequired)
	}
	return err
}

func wrapRuleProposalHubError(hubCtx *HubContext, action string, err error) error {
	formatted := formatRuleProposalAPIError(err)
	if formatted != err {
		return formatted
	}
	return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to %s: %w", action, err))
}

func shortProposalID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func shortProposalDigest(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

func formatProposalExpiry(expiresAt time.Time) string {
	if expiresAt.IsZero() {
		return "-"
	}
	return expiresAt.UTC().Format(time.RFC3339)
}

func formatProposalTargetColumn(p hubclient.RuleProposalView) string {
	if p.TargetID == nil || strings.TrimSpace(*p.TargetID) == "" {
		return "-"
	}
	id := shortProposalID(strings.TrimSpace(*p.TargetID))
	if p.Diff != nil && strings.TrimSpace(p.Diff.TargetName) != "" {
		return fmt.Sprintf("%s (%s)", id, p.Diff.TargetName)
	}
	return id
}

func formatProposalBaseRevision(rev *int64) string {
	if rev == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *rev)
}

func formatProposalProposer(p hubclient.RuleProposalView) string {
	label := strings.TrimSpace(p.ProposerLabel)
	if label == "" {
		label = strings.TrimSpace(p.ProposerPrincipalID)
	}
	if p.ProposerDeleted && !strings.Contains(strings.ToLower(label), "deleted") {
		if label == "" {
			return "proposer deleted"
		}
		return label + " (deleted)"
	}
	if label == "" {
		return "-"
	}
	return label
}

func runRuleProposalsList(cmd *cobra.Command, _ []string) error {
	statusFlag, _ := cmd.Flags().GetString("status")
	pendingFlag, _ := cmd.Flags().GetBool("pending")
	targetFlag, _ := cmd.Flags().GetString("target")
	mineFlag, _ := cmd.Flags().GetBool("mine")
	limitFlag, _ := cmd.Flags().GetInt("limit")
	cursorFlag, _ := cmd.Flags().GetString("cursor")
	wantJSON := ruleProposalsWantJSON(cmd)

	if limitFlag < 0 {
		return newUsageError("--limit must be non-negative")
	}

	status := strings.ToLower(strings.TrimSpace(statusFlag))
	if pendingFlag {
		if cmd.Flags().Changed("status") && status != "" && status != "pending" {
			return newUsageError("--pending cannot be combined with --status %q", statusFlag)
		}
		status = "pending"
	}
	switch status {
	case "", "all":
		status = ""
	case "pending", "approved", "rejected", "withdrawn", "stale", "expired":
	default:
		return newUsageError("invalid --status %q (must be pending, approved, rejected, withdrawn, stale, expired, or all)", statusFlag)
	}

	if mineFlag && resolveMode() != ModeAgent {
		return newUsageError("--mine is only available in agent mode (agent callers are automatically scoped to their own proposals)")
	}

	prevTriggerJSON := triggerOutputJSON
	if wantJSON {
		triggerOutputJSON = true
	}
	defer func() { triggerOutputJSON = prevTriggerJSON }()

	hubCtx, projectID, ctx, cancel, err := ruleProposalsHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	opts := &hubclient.ListRuleProposalsOptions{
		Consumer: "trigger",
		Status:   status,
		TargetID: strings.TrimSpace(targetFlag),
		Page: apiclient.PageOptions{
			Limit:  limitFlag,
			Cursor: strings.TrimSpace(cursorFlag),
		},
	}

	resp, err := hubCtx.Client.RuleProposals(projectID).List(ctx, opts)
	if err != nil {
		return wrapRuleProposalHubError(hubCtx, "list rule proposals", err)
	}

	if wantJSON {
		return outputTriggerJSON(resp)
	}

	callerScoped := isCallerScopedTriggerView(hubCtx, resp.Scope)
	if len(resp.Proposals) == 0 {
		if callerScoped {
			fmt.Println("No rule proposals submitted by this agent.")
		} else {
			fmt.Println("No rule proposals found.")
		}
		return nil
	}

	if callerScoped {
		fmt.Println("Note: showing only rule proposals submitted by this agent.")
		fmt.Println()
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tVERB\tTARGET\tPROPOSER\tSTATUS\tEXPIRES\tBASE REV\tDIGEST")
	for _, p := range resp.Proposals {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			triggerTerminalText(shortProposalID(p.ID), false),
			triggerTerminalText(p.Verb, false),
			triggerTerminalText(formatProposalTargetColumn(p), false),
			triggerTerminalText(formatProposalProposer(p), false),
			triggerTerminalText(p.Status, false),
			triggerTerminalText(formatProposalExpiry(p.ExpiresAt), false),
			formatProposalBaseRevision(p.BaseRevision),
			triggerTerminalText(shortProposalDigest(p.ContentDigest), false),
		)
	}
	_ = w.Flush()

	if resp.NextCursor != "" {
		fmt.Printf("\nNext cursor: %s\n", triggerTerminalText(resp.NextCursor, false))
	}
	return nil
}

func printRuleProposalDetail(out io.Writer, p *hubclient.RuleProposalView) {
	if p == nil {
		return
	}
	_, _ = fmt.Fprintf(out, "Rule Proposal: %s\n", triggerTerminalText(p.ID, false))
	_, _ = fmt.Fprintf(out, "  Project:        %s\n", triggerTerminalText(p.ProjectID, false))
	_, _ = fmt.Fprintf(out, "  Consumer:       %s\n", triggerTerminalText(p.Consumer, false))
	_, _ = fmt.Fprintf(out, "  Verb:           %s\n", triggerTerminalText(p.Verb, false))
	_, _ = fmt.Fprintf(out, "  Status:         %s\n", triggerTerminalText(p.Status, false))
	if p.TargetID != nil && strings.TrimSpace(*p.TargetID) != "" {
		targetLine := strings.TrimSpace(*p.TargetID)
		if p.Diff != nil && strings.TrimSpace(p.Diff.TargetName) != "" {
			targetLine = fmt.Sprintf("%s (%s)", targetLine, strings.TrimSpace(p.Diff.TargetName))
		}
		_, _ = fmt.Fprintf(out, "  Target:         %s\n", triggerTerminalText(targetLine, false))
	} else {
		_, _ = fmt.Fprintf(out, "  Target:         - (new trigger)\n")
	}
	if p.BaseRevision != nil {
		_, _ = fmt.Fprintf(out, "  Base Revision:  %d\n", *p.BaseRevision)
	}
	if strings.TrimSpace(p.BaseTargetDigest) != "" {
		_, _ = fmt.Fprintf(out, "  Base Digest:    %s\n", triggerTerminalText(p.BaseTargetDigest, false))
	}
	_, _ = fmt.Fprintf(out, "  Content Digest: %s\n", triggerTerminalText(p.ContentDigest, false))

	proposerLine := formatProposalProposer(*p)
	if p.ProposerPrincipalKind != "" && p.ProposerPrincipalID != "" {
		proposerLine = fmt.Sprintf("%s (%s:%s)", proposerLine, p.ProposerPrincipalKind, p.ProposerPrincipalID)
	}
	_, _ = fmt.Fprintf(out, "  Proposer:       %s\n", triggerTerminalText(proposerLine, false))
	if !p.CreatedAt.IsZero() {
		_, _ = fmt.Fprintf(out, "  Created:        %s\n", p.CreatedAt.UTC().Format(time.RFC3339))
	}
	if !p.ExpiresAt.IsZero() {
		_, _ = fmt.Fprintf(out, "  Expires:        %s\n", p.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if p.DecisionRef != nil && strings.TrimSpace(*p.DecisionRef) != "" {
		_, _ = fmt.Fprintf(out, "  Decision Ref:   %s\n", triggerTerminalText(*p.DecisionRef, false))
	}
	if p.ApproverPrincipalID != nil && strings.TrimSpace(*p.ApproverPrincipalID) != "" {
		approver := strings.TrimSpace(*p.ApproverPrincipalID)
		if p.ApproverPrincipalKind != nil && strings.TrimSpace(*p.ApproverPrincipalKind) != "" {
			approver = strings.TrimSpace(*p.ApproverPrincipalKind) + ":" + approver
		}
		_, _ = fmt.Fprintf(out, "  Approver:       %s\n", triggerTerminalText(approver, false))
	}
	if p.DecidedAt != nil && !p.DecidedAt.IsZero() {
		_, _ = fmt.Fprintf(out, "  Decided:        %s\n", p.DecidedAt.UTC().Format(time.RFC3339))
	}
	if p.GovernsProposer {
		reason := strings.TrimSpace(p.GovernsProposerReason)
		if reason == "" {
			reason = "proposal modifies or deletes a rule that governs the proposing agent"
		}
		_, _ = fmt.Fprintf(out, "  Warning:        governs proposer (%s)\n", triggerTerminalText(reason, false))
	}
	if strings.TrimSpace(p.Summary) != "" {
		_, _ = fmt.Fprintf(out, "  Summary:        %s\n", triggerTerminalText(p.Summary, false))
	}
	if p.Diff != nil {
		_, _ = fmt.Fprintf(out, "  Diff:\n")
		if len(p.Diff.Before) > 0 {
			printProposalMapSection(out, "Before", p.Diff.Before)
		}
		if len(p.Diff.After) > 0 {
			printProposalMapSection(out, "After", p.Diff.After)
		}
	}
	if strings.TrimSpace(p.Content) != "" {
		_, _ = fmt.Fprintf(out, "  Content (redacted by Hub):\n")
		for _, line := range strings.Split(strings.TrimRight(p.Content, "\n"), "\n") {
			_, _ = fmt.Fprintf(out, "    %s\n", triggerTerminalText(line, false))
		}
	}
}

func printProposalMapSection(out io.Writer, label string, m map[string]any) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	_, _ = fmt.Fprintf(out, "    %s:\n", label)
	for _, k := range keys {
		b, err := json.Marshal(m[k])
		val := fmt.Sprintf("%v", m[k])
		if err == nil {
			val = string(b)
		}
		_, _ = fmt.Fprintf(out, "      %s: %s\n", triggerTerminalText(k, false), triggerTerminalText(val, false))
	}
}

func runRuleProposalsShow(cmd *cobra.Command, args []string) error {
	proposalID := strings.TrimSpace(args[0])
	if proposalID == "" {
		return newUsageError("proposal ID is required")
	}
	wantJSON := ruleProposalsWantJSON(cmd)

	prevTriggerJSON := triggerOutputJSON
	if wantJSON {
		triggerOutputJSON = true
	}
	defer func() { triggerOutputJSON = prevTriggerJSON }()

	hubCtx, projectID, ctx, cancel, err := ruleProposalsHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	prop, err := hubCtx.Client.RuleProposals(projectID).Get(ctx, proposalID)
	if err != nil {
		return wrapRuleProposalHubError(hubCtx, "get rule proposal", err)
	}

	if wantJSON {
		return outputTriggerJSON(prop)
	}

	printRuleProposalDetail(os.Stdout, prop)
	return nil
}

// resolveApproveDigestAndConfirm resolves the contentDigest and optional
// baseRevision for approval. When --content-digest is omitted:
//   - non-interactively, it fails with a usage error requiring --content-digest;
//   - interactively, it fetches and prints the proposal summary/diff/digest and
//     asks for explicit [y/N] confirmation before binding the fetched digest.
func resolveApproveDigestAndConfirm(
	ctx context.Context,
	hubCtx *HubContext,
	projectID string,
	proposalID string,
	digestFlag string,
	baseRevFlag int64,
	baseRevChanged bool,
	wantJSON bool,
) (*hubclient.ApproveRuleProposalRequest, bool, error) {
	digest := strings.TrimSpace(digestFlag)
	if digest != "" {
		req := &hubclient.ApproveRuleProposalRequest{
			ContentDigest: digest,
		}
		if baseRevChanged {
			rev := baseRevFlag
			req.BaseRevision = &rev
		}
		return req, true, nil
	}

	if wantJSON || !ruleProposalApproveStdinIsTerminal() || !ruleProposalApproveStdoutIsTerminal() {
		return nil, false, newUsageError("--content-digest <sha256> is required when approving non-interactively or with --json (inspect first with: scion rule proposals show %s or scion rule proposals list --json)", proposalID)
	}

	prop, err := hubCtx.Client.RuleProposals(projectID).Get(ctx, proposalID)
	if err != nil {
		return nil, false, wrapRuleProposalHubError(hubCtx, "get rule proposal", err)
	}

	printRuleProposalDetail(os.Stdout, prop)
	_, _ = fmt.Fprint(os.Stdout, "\nApprove this rule proposal? [y/N]: ")
	reader := bufio.NewReader(ruleProposalApproveStdin)
	line, readErr := reader.ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, false, fmt.Errorf("failed to read confirmation: %w", readErr)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return nil, false, nil
	}

	req := &hubclient.ApproveRuleProposalRequest{
		ContentDigest: prop.ContentDigest,
		BaseRevision:  prop.BaseRevision,
	}
	if baseRevChanged {
		rev := baseRevFlag
		req.BaseRevision = &rev
	}
	return req, true, nil
}

func runRuleProposalsApprove(cmd *cobra.Command, args []string) error {
	proposalID := strings.TrimSpace(args[0])
	if proposalID == "" {
		return newUsageError("proposal ID is required")
	}
	digestFlag, _ := cmd.Flags().GetString("content-digest")
	baseRevFlag, _ := cmd.Flags().GetInt64("base-revision")
	baseRevChanged := cmd.Flags().Changed("base-revision")
	wantJSON := ruleProposalsWantJSON(cmd)

	prevTriggerJSON := triggerOutputJSON
	if wantJSON {
		triggerOutputJSON = true
	}
	defer func() { triggerOutputJSON = prevTriggerJSON }()

	hubCtx, projectID, ctx, cancel, err := ruleProposalsHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	req, confirmed, err := resolveApproveDigestAndConfirm(ctx, hubCtx, projectID, proposalID, digestFlag, baseRevFlag, baseRevChanged, wantJSON)
	if err != nil {
		return err
	}
	if !confirmed {
		fmt.Println("Approval cancelled.")
		return nil
	}

	resp, err := hubCtx.Client.RuleProposals(projectID).Approve(ctx, proposalID, req)
	if err != nil {
		return wrapRuleProposalHubError(hubCtx, "approve rule proposal", err)
	}

	if wantJSON {
		return outputTriggerJSON(resp)
	}

	fmt.Printf("Rule proposal approved: %s\n", triggerTerminalText(resp.Proposal.ID, false))
	fmt.Printf("  Verb:   %s\n", triggerTerminalText(resp.Proposal.Verb, false))
	fmt.Printf("  Status: %s\n", triggerTerminalText(resp.Proposal.Status, false))
	if resp.Trigger != nil {
		fmt.Printf("  Trigger: %s (%s, status=%s)\n",
			triggerTerminalText(resp.Trigger.ID, false),
			triggerTerminalText(resp.Trigger.Name, false),
			triggerTerminalText(resp.Trigger.Status, false),
		)
	}
	return nil
}

func runRuleProposalsReject(cmd *cobra.Command, args []string) error {
	proposalID := strings.TrimSpace(args[0])
	if proposalID == "" {
		return newUsageError("proposal ID is required")
	}
	reason, _ := cmd.Flags().GetString("reason")
	wantJSON := ruleProposalsWantJSON(cmd)

	prevTriggerJSON := triggerOutputJSON
	if wantJSON {
		triggerOutputJSON = true
	}
	defer func() { triggerOutputJSON = prevTriggerJSON }()

	hubCtx, projectID, ctx, cancel, err := ruleProposalsHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	var req *hubclient.RejectRuleProposalRequest
	if strings.TrimSpace(reason) != "" {
		req = &hubclient.RejectRuleProposalRequest{Reason: strings.TrimSpace(reason)}
	}

	prop, err := hubCtx.Client.RuleProposals(projectID).Reject(ctx, proposalID, req)
	if err != nil {
		return wrapRuleProposalHubError(hubCtx, "reject rule proposal", err)
	}

	if wantJSON {
		return outputTriggerJSON(prop)
	}

	fmt.Printf("Rule proposal rejected: %s (status=%s)\n",
		triggerTerminalText(prop.ID, false),
		triggerTerminalText(prop.Status, false),
	)
	return nil
}

func runRuleProposalsWithdraw(cmd *cobra.Command, args []string) error {
	proposalID := strings.TrimSpace(args[0])
	if proposalID == "" {
		return newUsageError("proposal ID is required")
	}
	reason, _ := cmd.Flags().GetString("reason")
	wantJSON := ruleProposalsWantJSON(cmd)

	prevTriggerJSON := triggerOutputJSON
	if wantJSON {
		triggerOutputJSON = true
	}
	defer func() { triggerOutputJSON = prevTriggerJSON }()

	hubCtx, projectID, ctx, cancel, err := ruleProposalsHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	var req *hubclient.RejectRuleProposalRequest
	if strings.TrimSpace(reason) != "" {
		req = &hubclient.RejectRuleProposalRequest{Reason: strings.TrimSpace(reason)}
	}

	prop, err := hubCtx.Client.RuleProposals(projectID).Withdraw(ctx, proposalID, req)
	if err != nil {
		return wrapRuleProposalHubError(hubCtx, "withdraw rule proposal", err)
	}

	if wantJSON {
		return outputTriggerJSON(prop)
	}

	fmt.Printf("Rule proposal withdrawn: %s (status=%s)\n",
		triggerTerminalText(prop.ID, false),
		triggerTerminalText(prop.Status, false),
	)
	return nil
}

// handleTriggerProposalSubmitted checks if err is a *hubclient.RuleProposalSubmittedError
// (returned on HTTP 202 Accepted when an agent's trigger mutation is routed to
// the rule proposal path). If so, it prints the submitted-proposal message (or
// JSON payload) and returns (true, nil).
func handleTriggerProposalSubmitted(err error) (bool, error) {
	var propErr *hubclient.RuleProposalSubmittedError
	if !errors.As(err, &propErr) {
		return false, nil
	}
	if isTriggerJSONOutput() {
		return true, outputTriggerJSON(propErr.Response)
	}
	id := triggerTerminalText(strings.TrimSpace(propErr.Response.Proposal.ID), false)
	dec := triggerTerminalText(propErr.EffectiveDecisionRef(), false)
	if dec != "" {
		fmt.Printf("submitted for approval (proposal %s, decision %s)\n", id, dec)
	} else {
		fmt.Printf("submitted for approval (proposal %s)\n", id)
	}
	if id != "" {
		fmt.Printf("Check status: scion rule proposals show %s\n", id)
	}
	return true, nil
}
