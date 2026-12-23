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
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	projectAppUpgradeRef        string
	projectAppUpgradeDryRun     bool
	projectAppUpgradeAckExec    bool
	projectAppUpgradeYes        bool
	projectAppUpgradeResolution []string
)

var projectAppUpgradeCmd = &cobra.Command{
	Use:   "upgrade",
	Short: "Upgrade the Scion Application bound to the current project",
	Long: `Preview and apply an upgrade of the Scion Application bound to the current
project on the Hub.

Always runs a dry-run preview first to display changed items, executable content
changes (hooks, harness configs, bin/, scripts/, binaries), setting merges,
conflicts, and affected running agents. The confirmed upgrade pins the exact
snapshot digest (expectedDigest) and binding revision (expectedRevision) from
the preview.

Use --ref to switch to a different branch, tag, or commit SHA. Pass --dry-run to
inspect without applying, or --yes (with --acknowledge-executable-content when
executable content changes) to confirm non-interactively.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		resolutions, err := parseAppUpgradeResolutions(projectAppUpgradeResolution)
		if err != nil {
			return err
		}
		format, err := settingsOutputFormat()
		if err != nil {
			return err
		}
		client, projectID, err := resolveProjectForApp()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
		defer cancel()
		return runProjectAppUpgrade(ctx, client.Projects(), projectID, projectAppUpgradeOptions{
			Ref:                          strings.TrimSpace(projectAppUpgradeRef),
			DryRun:                       projectAppUpgradeDryRun,
			AcknowledgeExecutableContent: projectAppUpgradeAckExec,
			Yes:                          projectAppUpgradeYes,
			Resolutions:                  resolutions,
			JSONOut:                      format == "json",
			IsTTY:                        term.IsTerminal(int(os.Stdin.Fd())),
			In:                           cmd.InOrStdin(),
			Out:                          cmd.OutOrStdout(),
		})
	},
}

func init() {
	projectAppUpgradeCmd.Flags().StringVar(&projectAppUpgradeRef, "ref", "",
		"Target git ref (branch, tag, or commit SHA); defaults to the binding's tracked ref")
	projectAppUpgradeCmd.Flags().BoolVar(&projectAppUpgradeDryRun, "dry-run", false,
		"Preview the upgrade plan without applying changes")
	projectAppUpgradeCmd.Flags().BoolVar(&projectAppUpgradeAckExec, "acknowledge-executable-content", false,
		"Acknowledge executable content changes (hooks, bin/, scripts/, harness commands)")
	projectAppUpgradeCmd.Flags().BoolVarP(&projectAppUpgradeYes, "yes", "y", false,
		"Skip interactive confirmation prompt")
	projectAppUpgradeCmd.Flags().StringArrayVar(&projectAppUpgradeResolution, "resolve", nil,
		"Resolve a naming conflict as <item-id>=<action> (e.g., template/foo=rename:foo-app); repeatable")
}

type projectAppUpgradeOptions struct {
	Ref                          string
	DryRun                       bool
	AcknowledgeExecutableContent bool
	Yes                          bool
	Resolutions                  map[string]string
	JSONOut                      bool
	IsTTY                        bool
	In                           io.Reader
	Out                          io.Writer
}

func parseAppUpgradeResolutions(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		idx := strings.IndexByte(entry, '=')
		if idx <= 0 || idx == len(entry)-1 {
			return nil, newUsageError("invalid --resolve value %q: expected <item-id>=<action>", entry)
		}
		k := strings.TrimSpace(entry[:idx])
		v := strings.TrimSpace(entry[idx+1:])
		if k == "" || v == "" {
			return nil, newUsageError("invalid --resolve value %q: expected <item-id>=<action>", entry)
		}
		out[k] = v
	}
	return out, nil
}

func runProjectAppUpgrade(ctx context.Context, projects hubclient.ProjectService, projectID string, opts projectAppUpgradeOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}

	appResp, err := projects.GetApp(ctx, projectID)
	if err != nil {
		return err
	}
	if appResp == nil || appResp.Binding == nil {
		return fmt.Errorf("no application is bound to this project")
	}
	binding := appResp.Binding

	dryResp, err := projects.UpgradeApp(ctx, projectID, &hubclient.ProjectAppUpgradeRequest{
		Ref:         opts.Ref,
		DryRun:      true,
		Resolutions: opts.Resolutions,
	})
	if err != nil {
		return err
	}

	if opts.DryRun {
		return renderProjectAppUpgradeOutput(out, dryResp, "upgrade", opts.JSONOut)
	}

	if dryResp.Plan != nil {
		if len(dryResp.Plan.Conflicts) > 0 {
			if !opts.JSONOut {
				printDetailedAppUpgradePlan(out, dryResp.Plan)
			}
			return fmt.Errorf("upgrade plan has %d unresolved naming conflict(s); pass --resolve <item-id>=rename:<new-slug> to resolve", len(dryResp.Plan.Conflicts))
		}
		if len(dryResp.Plan.Violations) > 0 {
			if !opts.JSONOut {
				printDetailedAppUpgradePlan(out, dryResp.Plan)
			}
			return fmt.Errorf("upgrade plan failed validation with %d violation(s)", len(dryResp.Plan.Violations))
		}
	}

	ackExec, err := confirmAppPlanMutation(out, in, "upgrade", dryResp, opts.Yes, opts.AcknowledgeExecutableContent, opts.JSONOut, opts.IsTTY)
	if err != nil {
		return err
	}

	applied, err := projects.UpgradeApp(ctx, projectID, &hubclient.ProjectAppUpgradeRequest{
		Ref:                          opts.Ref,
		DryRun:                       false,
		ExpectedRevision:             binding.Revision,
		ExpectedDigest:               dryResp.SnapshotDigest,
		AcknowledgeExecutableContent: ackExec,
		Resolutions:                  opts.Resolutions,
	})
	if err != nil {
		return err
	}
	return renderProjectAppUpgradeOutput(out, applied, "upgrade", opts.JSONOut)
}

// confirmAppPlanMutation previews the dry-run plan and handles confirmation and
// executable-content acknowledgement (security control A1) for upgrade and rollback.
func confirmAppPlanMutation(
	out io.Writer,
	in io.Reader,
	action string,
	dryResp *hubclient.ProjectAppUpgradeResponse,
	yes bool,
	ackFlag bool,
	jsonOut bool,
	isTTY bool,
) (bool, error) {
	hasExec := dryResp.Plan != nil && len(dryResp.Plan.ExecutableChanges) > 0

	if yes {
		if hasExec {
			// Accept either --acknowledge-executable-content or --yes (matching
			// project_import.go and project_app_sync.go), so both explicit and
			// scripted non-interactive invocations work smoothly.
			return true, nil
		}
		return ackFlag, nil
	}

	if jsonOut {
		if hasExec {
			return false, fmt.Errorf("refusing %s with %d executable content change(s) in JSON mode without --yes --acknowledge-executable-content",
				action, len(dryResp.Plan.ExecutableChanges))
		}
		return false, fmt.Errorf("refusing %s in JSON mode without --yes", action)
	}
	if !isTTY {
		if hasExec {
			return false, fmt.Errorf("refusing non-interactive %s with %d executable content change(s) without --yes --acknowledge-executable-content",
				action, len(dryResp.Plan.ExecutableChanges))
		}
		return false, fmt.Errorf("refusing non-interactive %s without --yes", action)
	}

	_, _ = fmt.Fprintf(out, "Planned %s target snapshot: %s\n", action, safeLine(dryResp.SnapshotDigest))
	if dryResp.SourceCommit != "" {
		_, _ = fmt.Fprintf(out, "Target commit: %s\n", safeLine(dryResp.SourceCommit))
	}
	printDetailedAppUpgradePlan(out, dryResp.Plan)

	if hasExec && !ackFlag {
		_, _ = fmt.Fprintf(out, "Proceed with %s and acknowledge %d executable content change(s)? [y/N]: ",
			action, len(dryResp.Plan.ExecutableChanges))
	} else {
		_, _ = fmt.Fprintf(out, "Proceed with %s? [y/N]: ", action)
	}

	reader := bufio.NewReader(in)
	line, readErr := reader.ReadString('\n')
	if readErr != nil && readErr != io.EOF {
		return false, fmt.Errorf("read confirmation: %w", readErr)
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer != "y" && answer != "yes" {
		return false, fmt.Errorf("%s aborted by user", action)
	}
	return hasExec || ackFlag, nil
}

func renderProjectAppUpgradeOutput(out io.Writer, resp *hubclient.ProjectAppUpgradeResponse, action string, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	if resp.DryRun {
		_, _ = fmt.Fprintf(out, "Dry run (%s): target snapshot digest %s\n", action, safeLine(resp.SnapshotDigest))
		if resp.SourceCommit != "" {
			_, _ = fmt.Fprintf(out, "Target commit: %s\n", safeLine(resp.SourceCommit))
		}
		printDetailedAppUpgradePlan(out, resp.Plan)
		return nil
	}
	rev := int64(0)
	if resp.Binding != nil {
		rev = resp.Binding.Revision
	}
	verb := "Upgraded"
	switch action {
	case "rollback":
		verb = "Rolled back"
	case "attach":
		verb = "Attached"
	}
	_, _ = fmt.Fprintf(out, "%s application to snapshot %s (revision %d).\n", verb, safeLine(resp.SnapshotDigest), rev)
	if resp.SourceCommit != "" {
		_, _ = fmt.Fprintf(out, "Commit: %s\n", safeLine(resp.SourceCommit))
	}
	printDetailedAppUpgradePlan(out, resp.Plan)
	return nil
}

func printDetailedAppUpgradePlan(out io.Writer, plan *hubclient.ProjectAppUpgradePlan) {
	if plan == nil {
		return
	}
	if plan.From.Digest != "" || plan.To.Digest != "" {
		_, _ = fmt.Fprintf(out, "  From: %s", safeLine(plan.From.Digest))
		if plan.From.Version != "" {
			_, _ = fmt.Fprintf(out, " (v%s)", safeLine(plan.From.Version))
		}
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintf(out, "  To:   %s", safeLine(plan.To.Digest))
		if plan.To.Version != "" {
			_, _ = fmt.Fprintf(out, " (v%s)", safeLine(plan.To.Version))
		}
		_, _ = fmt.Fprintln(out)
	}

	changedItems := 0
	for _, it := range plan.Items {
		if it.Op == "unchanged" {
			continue
		}
		changedItems++
		_, _ = fmt.Fprintf(out, "  [%s] %s/%s\n", safeLine(it.Op), safeLine(it.Kind), safeLine(it.Slug))
	}
	if changedItems == 0 && len(plan.ExecutableChanges) == 0 && len(plan.Settings) == 0 && len(plan.EnvValues) == 0 {
		_, _ = fmt.Fprintln(out, "  No content changes.")
	}

	if len(plan.ExecutableChanges) > 0 {
		_, _ = fmt.Fprintf(out, "  Executable content changes (%d):\n", len(plan.ExecutableChanges))
		for _, ec := range plan.ExecutableChanges {
			binTag := ""
			if ec.HasBinary {
				binTag = " [binary]"
			}
			_, _ = fmt.Fprintf(out, "    - [%s] %s %s: %s%s\n",
				safeLine(ec.Op), safeLine(ec.Kind), safeLine(ec.Target), safeLine(ec.Summary), binTag)
		}
	}
	if len(plan.Settings) > 0 {
		_, _ = fmt.Fprintf(out, "  Settings merge (%d):\n", len(plan.Settings))
		for _, sm := range plan.Settings {
			_, _ = fmt.Fprintf(out, "    - %s: %s (effective: %s)\n", safeLine(sm.Key), safeLine(sm.Outcome), safeLine(sm.Effective))
		}
	}
	if len(plan.EnvValues) > 0 {
		_, _ = fmt.Fprintf(out, "  Env value merge (%d):\n", len(plan.EnvValues))
		for _, sm := range plan.EnvValues {
			_, _ = fmt.Fprintf(out, "    - %s: %s (effective: %s)\n", safeLine(sm.Key), safeLine(sm.Outcome), safeLine(sm.Effective))
		}
	}
	if len(plan.NewRequirements) > 0 {
		_, _ = fmt.Fprintf(out, "  New requirements (%d):\n", len(plan.NewRequirements))
		for _, req := range plan.NewRequirements {
			_, _ = fmt.Fprintf(out, "    - [%s] %s\n", safeLine(req.Kind), safeLine(req.Key))
		}
	}
	if len(plan.Conflicts) > 0 {
		_, _ = fmt.Fprintf(out, "  Conflicts (%d):\n", len(plan.Conflicts))
		for _, c := range plan.Conflicts {
			_, _ = fmt.Fprintf(out, "    - %s: %s\n", safeLine(c.ItemID), safeLine(c.Reason))
		}
	}
	if len(plan.Violations) > 0 {
		_, _ = fmt.Fprintf(out, "  Violations (%d):\n", len(plan.Violations))
		for _, v := range plan.Violations {
			_, _ = fmt.Fprintf(out, "    - [%s] %s: %s\n", safeLine(v.Code), safeLine(v.ItemID), safeLine(v.Message))
		}
	}
	if len(plan.Shadowed) > 0 {
		_, _ = fmt.Fprintf(out, "  Shadowed bin/ names (appended to PATH): %s\n", safeLine(strings.Join(plan.Shadowed, ", ")))
	}
	if len(plan.AffectedAgents) > 0 {
		_, _ = fmt.Fprintf(out, "  Affected agents (will pick up new snapshot on next restart): %s\n",
			safeLine(strings.Join(plan.AffectedAgents, ", ")))
	}
	for _, w := range plan.Warnings {
		_, _ = fmt.Fprintf(out, "  Warning: %s\n", safeLine(w))
	}
}
