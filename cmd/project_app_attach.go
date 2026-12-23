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
	projectAppAttachRef        string
	projectAppAttachSubPath    string
	projectAppAttachDryRun     bool
	projectAppAttachAckExec    bool
	projectAppAttachYes        bool
	projectAppAttachResolution []string
)

var projectAppAttachCmd = &cobra.Command{
	Use:   "attach <source>",
	Short: "Attach an existing unbound project to a Scion Application source",
	Long: `Preview and attach an existing unbound project on the Hub to a v1alpha2
Scion Application source (a remote git repository URL or, on workstation Hubs,
a local directory path).

Always runs a dry-run preview first to display planned items, naming conflicts
with existing project resources, executable content (hooks, harness configs,
bin/, scripts/, binaries), setting merges, and affected running agents. The
confirmed attach pins the exact snapshot digest (expectedDigest) and resolved
source commit (expectedSourceCommit) from the preview.

Use --resolve <item-id>=<action> to resolve collisions with existing resources
using adopt (exact content match), replace, keep, or rename:<new-slug>.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		resolutions, err := parseAppUpgradeResolutions(projectAppAttachResolution)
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
		return runProjectAppAttach(ctx, client.Projects(), projectID, projectAppAttachOptions{
			SourceURL:                    strings.TrimSpace(args[0]),
			Ref:                          strings.TrimSpace(projectAppAttachRef),
			SubPath:                      strings.TrimSpace(projectAppAttachSubPath),
			DryRun:                       projectAppAttachDryRun,
			AcknowledgeExecutableContent: projectAppAttachAckExec,
			Yes:                          projectAppAttachYes,
			Resolutions:                  resolutions,
			JSONOut:                      format == "json",
			IsTTY:                        term.IsTerminal(int(os.Stdin.Fd())),
			In:                           cmd.InOrStdin(),
			Out:                          cmd.OutOrStdout(),
		})
	},
}

func init() {
	projectAppAttachCmd.Flags().StringVar(&projectAppAttachRef, "ref", "",
		"Git branch, tag, or commit SHA to attach")
	projectAppAttachCmd.Flags().StringVar(&projectAppAttachSubPath, "path", "",
		"Sub-directory within the repository containing the application manifest")
	projectAppAttachCmd.Flags().BoolVar(&projectAppAttachDryRun, "dry-run", false,
		"Preview the attach plan without applying changes")
	projectAppAttachCmd.Flags().BoolVar(&projectAppAttachAckExec, "acknowledge-executable-content", false,
		"Acknowledge executable content (hooks, bin/, scripts/, harness commands)")
	projectAppAttachCmd.Flags().BoolVarP(&projectAppAttachYes, "yes", "y", false,
		"Skip interactive confirmation prompt")
	projectAppAttachCmd.Flags().StringArrayVar(&projectAppAttachResolution, "resolve", nil,
		"Resolve a resource conflict as <item-id>=<action> (adopt, replace, keep, or rename:<slug>); repeatable")
}

type projectAppAttachOptions struct {
	SourceURL                    string
	Ref                          string
	SubPath                      string
	DryRun                       bool
	AcknowledgeExecutableContent bool
	Yes                          bool
	Resolutions                  map[string]string
	JSONOut                      bool
	IsTTY                        bool
	In                           io.Reader
	Out                          io.Writer
}

func runProjectAppAttach(ctx context.Context, projects hubclient.ProjectService, projectID string, opts projectAppAttachOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}

	if opts.SourceURL == "" {
		return newUsageError("application source URL or path is required")
	}

	appResp, err := projects.GetApp(ctx, projectID)
	if err != nil {
		return err
	}
	if appResp != nil && appResp.Binding != nil {
		return fmt.Errorf("project is already bound to application %q; use 'scion project app upgrade' or 'scion project app detach' first", appResp.Binding.Name)
	}

	dryResp, err := projects.AttachApp(ctx, projectID, &hubclient.ProjectAppAttachRequest{
		SourceURL:   opts.SourceURL,
		Ref:         opts.Ref,
		SubPath:     opts.SubPath,
		DryRun:      true,
		Resolutions: opts.Resolutions,
	})
	if err != nil {
		return err
	}

	if opts.DryRun {
		return renderProjectAppUpgradeOutput(out, dryResp, "attach", opts.JSONOut)
	}

	if dryResp.Plan != nil {
		if len(dryResp.Plan.Conflicts) > 0 {
			if !opts.JSONOut {
				printDetailedAppUpgradePlan(out, dryResp.Plan)
			}
			return fmt.Errorf("attach plan has %d unresolved conflict(s); pass --resolve <item-id>=<adopt|replace|keep|rename:<slug>> to resolve", len(dryResp.Plan.Conflicts))
		}
		if len(dryResp.Plan.Violations) > 0 {
			if !opts.JSONOut {
				printDetailedAppUpgradePlan(out, dryResp.Plan)
			}
			return fmt.Errorf("attach plan failed validation with %d violation(s)", len(dryResp.Plan.Violations))
		}
	}

	ackExec, err := confirmAppPlanMutation(out, in, "attach", dryResp, opts.Yes, opts.AcknowledgeExecutableContent, opts.JSONOut, opts.IsTTY)
	if err != nil {
		return err
	}

	applied, err := projects.AttachApp(ctx, projectID, &hubclient.ProjectAppAttachRequest{
		SourceURL:                    opts.SourceURL,
		Ref:                          opts.Ref,
		SubPath:                      opts.SubPath,
		DryRun:                       false,
		ExpectedDigest:               dryResp.SnapshotDigest,
		ExpectedSourceCommit:         dryResp.SourceCommit,
		AcknowledgeExecutableContent: ackExec,
		Resolutions:                  opts.Resolutions,
	})
	if err != nil {
		return err
	}
	return renderProjectAppUpgradeOutput(out, applied, "attach", opts.JSONOut)
}
