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
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	projectAppRollbackToDigest string
	projectAppRollbackDryRun   bool
	projectAppRollbackAckExec  bool
	projectAppRollbackYes      bool
)

var projectAppRollbackCmd = &cobra.Command{
	Use:   "rollback",
	Short: "Roll back the project's Scion Application to a retained snapshot",
	Long: `Preview and apply a rollback of the Scion Application bound to the current
project to a previously retained snapshot from binding history (no network fetch).

Defaults to the most recent prior snapshot in binding history. Pass --to-digest
to target a specific retained snapshot digest. Always runs a dry-run preview
first and requires acknowledgement of any executable content changes.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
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
		return runProjectAppRollback(ctx, client.Projects(), projectID, projectAppRollbackOptions{
			ToDigest:                     strings.TrimSpace(projectAppRollbackToDigest),
			DryRun:                       projectAppRollbackDryRun,
			AcknowledgeExecutableContent: projectAppRollbackAckExec,
			Yes:                          projectAppRollbackYes,
			JSONOut:                      format == "json",
			IsTTY:                        term.IsTerminal(int(os.Stdin.Fd())),
			In:                           cmd.InOrStdin(),
			Out:                          cmd.OutOrStdout(),
		})
	},
}

func init() {
	projectAppRollbackCmd.Flags().StringVar(&projectAppRollbackToDigest, "to-digest", "",
		"Retained snapshot digest to roll back to (default: most recent history entry)")
	projectAppRollbackCmd.Flags().BoolVar(&projectAppRollbackDryRun, "dry-run", false,
		"Preview the rollback plan without applying changes")
	projectAppRollbackCmd.Flags().BoolVar(&projectAppRollbackAckExec, "acknowledge-executable-content", false,
		"Acknowledge executable content changes during rollback")
	projectAppRollbackCmd.Flags().BoolVarP(&projectAppRollbackYes, "yes", "y", false,
		"Skip interactive confirmation prompt")
}

type projectAppRollbackOptions struct {
	ToDigest                     string
	DryRun                       bool
	AcknowledgeExecutableContent bool
	Yes                          bool
	JSONOut                      bool
	IsTTY                        bool
	In                           io.Reader
	Out                          io.Writer
}

func runProjectAppRollback(ctx context.Context, projects hubclient.ProjectService, projectID string, opts projectAppRollbackOptions) error {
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

	dryResp, err := projects.RollbackApp(ctx, projectID, &hubclient.ProjectAppRollbackRequest{
		ToDigest: opts.ToDigest,
		DryRun:   true,
	})
	if err != nil {
		return err
	}

	if opts.DryRun {
		return renderProjectAppUpgradeOutput(out, dryResp, "rollback", opts.JSONOut)
	}

	if dryResp.Plan != nil {
		if len(dryResp.Plan.Conflicts) > 0 {
			if !opts.JSONOut {
				printDetailedAppUpgradePlan(out, dryResp.Plan)
			}
			return fmt.Errorf("rollback plan has %d unresolved naming conflict(s)", len(dryResp.Plan.Conflicts))
		}
		if len(dryResp.Plan.Violations) > 0 {
			if !opts.JSONOut {
				printDetailedAppUpgradePlan(out, dryResp.Plan)
			}
			return fmt.Errorf("rollback plan failed validation with %d violation(s)", len(dryResp.Plan.Violations))
		}
	}

	ackExec, err := confirmAppPlanMutation(out, in, "rollback", dryResp, opts.Yes, opts.AcknowledgeExecutableContent, opts.JSONOut, opts.IsTTY)
	if err != nil {
		return err
	}

	targetDigest := opts.ToDigest
	if targetDigest == "" {
		targetDigest = dryResp.SnapshotDigest
	}

	applied, err := projects.RollbackApp(ctx, projectID, &hubclient.ProjectAppRollbackRequest{
		ToDigest:                     targetDigest,
		DryRun:                       false,
		ExpectedRevision:             binding.Revision,
		AcknowledgeExecutableContent: ackExec,
	})
	if err != nil {
		return err
	}
	return renderProjectAppUpgradeOutput(out, applied, "rollback", opts.JSONOut)
}
