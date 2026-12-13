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
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	setRemoteDefaultBranch        string
	setRemoteDryRun               bool
	setRemoteNoReconcileAgents    bool
	setRemoteGitHubInstallationID int64
)

// resolveProjectForSetRemote resolves the active project when the 1-arg form
// is used. Overridden in tests.
var resolveProjectForSetRemote = resolveLinkedProjectForSA

// setRemoteIsTerminal reports whether stdin is an interactive TTY. Overridden in tests.
var setRemoteIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

type setRemoteOptions struct {
	gitRemote            string
	defaultBranch        string
	defaultBranchSet     bool
	dryRun               bool
	noReconcileAgents    bool
	githubInstallationID int64
	githubInstallSet     bool
	yes                  bool
	jsonOutput           bool
	interactive          bool
}

type setRemoteIO struct {
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
	confirm func(prompt string) (bool, error)
}

var projectSetRemoteCmd = &cobra.Command{
	Use:   "set-remote [project] <new-remote-url>",
	Short: "Update the git remote URL for a git-backed project",
	Long: `Update the git remote URL (and optionally the default branch) for an existing
git-backed project on the Hub.

With two arguments, <project> can be a project name, slug, or ID. With one
argument, the active project is targeted (resolved via --project, local .scion,
or 'scion use').

By default, an interactive session previews the impact via a server dry-run
before prompting for confirmation. Pass --dry-run to inspect impact without
applying changes, or --yes/-y to apply without prompting (required in
non-interactive shells).

Examples:
  scion project set-remote https://github.com/acme/widgets.git
  scion project set-remote my-project git@gitlab.com:acme/widgets.git --yes
  scion project set-remote https://gitlab.com/acme/widgets.git --default-branch main --dry-run`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		var projectRef, newRemote string
		if len(args) == 2 {
			projectRef = strings.TrimSpace(args[0])
			newRemote = strings.TrimSpace(args[1])
		} else {
			newRemote = strings.TrimSpace(args[0])
		}
		if newRemote == "" {
			return newUsageError("new remote URL must not be empty")
		}

		opts := setRemoteOptions{
			gitRemote:            newRemote,
			defaultBranch:        setRemoteDefaultBranch,
			defaultBranchSet:     cmd.Flags().Changed("default-branch"),
			dryRun:               setRemoteDryRun,
			noReconcileAgents:    setRemoteNoReconcileAgents,
			githubInstallationID: setRemoteGitHubInstallationID,
			githubInstallSet:     cmd.Flags().Changed("github-installation-id"),
			yes:                  autoConfirm,
			jsonOutput:           isJSONOutput(),
			interactive:          setRemoteIsTerminal(),
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		defer cancel()

		var (
			client    hubclient.Client
			projectID string
			err       error
		)
		if projectRef != "" {
			client, projectID, err = resolveExplicitProjectForSetRemote(ctx, projectRef)
		} else {
			client, projectID, err = resolveProjectForSetRemote()
		}
		if err != nil {
			return err
		}

		sio := setRemoteIO{
			in:     cmd.InOrStdin(),
			out:    cmd.OutOrStdout(),
			errOut: cmd.ErrOrStderr(),
		}
		sio.confirm = func(prompt string) (bool, error) {
			return promptSetRemoteConfirm(sio.in, sio.errOut, prompt)
		}

		return runProjectSetRemote(ctx, client.Projects(), projectID, opts, sio)
	},
}

func resolveExplicitProjectForSetRemote(ctx context.Context, projectRef string) (hubclient.Client, string, error) {
	resolvedPath, _, err := config.ResolveProjectPath(projectPath)
	if err != nil {
		return nil, "", fmt.Errorf("failed to resolve project path: %w", err)
	}
	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return nil, "", fmt.Errorf("failed to load settings: %w", err)
	}
	client, uat, err := getHubClientUAT(settings)
	if err != nil {
		return nil, "", err
	}
	project, err := resolveProjectByNameOrID(ctx, client, projectRef, uat)
	if err != nil {
		return nil, "", fmt.Errorf("failed to find project: %w", err)
	}
	return client, project.ID, nil
}

func buildSetRemoteRequest(opts setRemoteOptions, dryRun bool) *hubclient.UpdateProjectGitRemoteRequest {
	reconcile := !opts.noReconcileAgents
	req := &hubclient.UpdateProjectGitRemoteRequest{
		GitRemote:       opts.gitRemote,
		DryRun:          dryRun,
		ReconcileAgents: &reconcile,
	}
	if opts.defaultBranchSet {
		b := opts.defaultBranch
		req.DefaultBranch = &b
	}
	if opts.githubInstallSet {
		id := opts.githubInstallationID
		req.GitHubInstallationID = &id
	}
	return req
}

func runProjectSetRemote(
	ctx context.Context,
	projects hubclient.ProjectService,
	projectID string,
	opts setRemoteOptions,
	sio setRemoteIO,
) error {
	if opts.dryRun {
		resp, err := projects.UpdateGitRemote(ctx, projectID, buildSetRemoteRequest(opts, true))
		if err != nil {
			return fmt.Errorf("failed to preview git remote update: %w", err)
		}
		if opts.jsonOutput {
			return writeSetRemoteJSON(sio.out, resp)
		}
		printSetRemoteImpact(sio.out, resp, true)
		return nil
	}

	if !opts.yes {
		if opts.jsonOutput || !opts.interactive {
			return errors.New("confirmation required: pass --yes to update git remote non-interactively")
		}
		preview, err := projects.UpdateGitRemote(ctx, projectID, buildSetRemoteRequest(opts, true))
		if err != nil {
			return fmt.Errorf("failed to preview git remote update: %w", err)
		}
		printSetRemoteImpact(sio.out, preview, true)
		confirmed, err := sio.confirm("Proceed with updating git remote? [y/N]: ")
		if err != nil {
			return err
		}
		if !confirmed {
			_, _ = fmt.Fprintln(sio.out, "Aborted.")
			return nil
		}
	}

	resp, err := projects.UpdateGitRemote(ctx, projectID, buildSetRemoteRequest(opts, false))
	if err != nil {
		return fmt.Errorf("failed to update git remote: %w", err)
	}
	if opts.jsonOutput {
		return writeSetRemoteJSON(sio.out, resp)
	}
	printSetRemoteImpact(sio.out, resp, false)
	printSetRemoteNextSteps(sio.out, resp)
	return nil
}

func writeSetRemoteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func promptSetRemoteConfirm(in io.Reader, errOut io.Writer, prompt string) (bool, error) {
	_, _ = fmt.Fprint(errOut, prompt)
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

func printSetRemoteImpact(w io.Writer, resp *hubclient.UpdateProjectGitRemoteResponse, dryRun bool) {
	if dryRun {
		_, _ = fmt.Fprintf(w, "Dry-run preview (change: %s)\n", resp.ChangeKind)
	} else {
		_, _ = fmt.Fprintf(w, "Git remote updated (change: %s)\n", resp.ChangeKind)
	}
	_, _ = fmt.Fprintf(w, "  Remote:   %s -> %s\n", resp.Previous.GitRemote, resp.Next.GitRemote)
	_, _ = fmt.Fprintf(w, "  Clone:    %s -> %s\n", resp.Previous.CloneURL, resp.Next.CloneURL)
	if resp.Previous.DefaultBranch != resp.Next.DefaultBranch {
		_, _ = fmt.Fprintf(w, "  Branch:   %s -> %s\n", resp.Previous.DefaultBranch, resp.Next.DefaultBranch)
	}
	if resp.Next.Provider != "" {
		_, _ = fmt.Fprintf(w, "  Provider: %s (%s)\n", resp.Next.Provider, resp.Next.Transport)
	} else {
		_, _ = fmt.Fprintf(w, "  Transport: %s\n", resp.Next.Transport)
	}

	if resp.GitHubApp.WillUnbind {
		if resp.GitHubApp.PreviousInstallationID != nil {
			_, _ = fmt.Fprintf(w, "  GitHub App: unbinding installation #%d\n", *resp.GitHubApp.PreviousInstallationID)
		} else {
			_, _ = fmt.Fprintln(w, "  GitHub App: unbinding existing installation")
		}
	}
	if len(resp.GitHubApp.ExtraReposCleared) > 0 {
		_, _ = fmt.Fprintf(w, "  Extra repos cleared: %s\n", strings.Join(resp.GitHubApp.ExtraReposCleared, ", "))
	}
	if resp.GitHubApp.ActiveTriggerCount > 0 && resp.GitHubApp.WillUnbind {
		_, _ = fmt.Fprintf(w, "  GitHub triggers: %d active trigger(s) will pause until re-associated\n", resp.GitHubApp.ActiveTriggerCount)
	}
	if resp.GitHubApp.NewInstallationID != nil {
		_, _ = fmt.Fprintf(w, "  GitHub App: associated with installation #%d\n", *resp.GitHubApp.NewInstallationID)
	} else if dryRun && resp.GitHubApp.AutoAssociateCandidate != nil {
		_, _ = fmt.Fprintf(w, "  GitHub App: will auto-associate with installation #%d (%s)\n",
			resp.GitHubApp.AutoAssociateCandidate.InstallationID, resp.GitHubApp.AutoAssociateCandidate.AccountLogin)
	}

	if resp.SCM.Transport == "ssh" {
		if resp.SCM.SSHHost != "" {
			_, _ = fmt.Fprintf(w, "  SSH: key configured=%v, host=%s:%d pinned=%v\n",
				resp.SCM.SSHKeyConfigured, resp.SCM.SSHHost, resp.SCM.SSHPort, resp.SCM.SSHHostPinned)
		}
	} else if len(resp.SCM.MatchingSecretKeys) > 0 {
		_, _ = fmt.Fprintf(w, "  HTTPS secrets matched: %s\n", strings.Join(resp.SCM.MatchingSecretKeys, ", "))
	} else if len(resp.SCM.ExpectedSecretKeys) > 0 && resp.GitHubApp.NewInstallationID == nil {
		_, _ = fmt.Fprintf(w, "  HTTPS secrets: none matched (expected one of: %s)\n", strings.Join(resp.SCM.ExpectedSecretKeys, ", "))
	}

	if resp.Agents.Total > 0 {
		_, _ = fmt.Fprintf(w, "  Agents: %d total (%d running, %d matching old remote, %d reconciled, %d stale)\n",
			resp.Agents.Total, resp.Agents.Running, resp.Agents.MatchingOldRemote, resp.Agents.Reconciled, resp.Agents.Stale)
	}

	for _, warn := range resp.Workspace.Warnings {
		_, _ = fmt.Fprintf(w, "  Warning: %s\n", warn)
	}
}

func printSetRemoteNextSteps(w io.Writer, resp *hubclient.UpdateProjectGitRemoteResponse) {
	var steps []string
	if resp.Workspace.SharingMode == "worktree-per-agent" && (resp.Workspace.ProjectType == "linked" || resp.Workspace.LocalCheckoutPath != "") {
		if resp.Workspace.LocalCheckoutPath != "" {
			steps = append(steps, fmt.Sprintf("Update local checkout (%s): git remote set-url origin %s", resp.Workspace.LocalCheckoutPath, resp.Next.CloneURL))
		} else {
			steps = append(steps, fmt.Sprintf("Update local checkout: git remote set-url origin %s", resp.Next.CloneURL))
		}
	}
	if resp.Next.Provider == "github" && resp.GitHubApp.NewInstallationID == nil && resp.GitHubApp.WillUnbind {
		steps = append(steps, "Re-bind GitHub App installation if needed: scion project github bind <installation-id>")
	}
	if resp.SCM.Transport == "ssh" && resp.SCM.SSHHost != "" && !resp.SCM.SSHHostPinned {
		steps = append(steps, fmt.Sprintf("Pin SSH host key for %s:%d: scion project git-key pin-host", resp.SCM.SSHHost, resp.SCM.SSHPort))
	}
	if resp.SCM.Transport == "https" && resp.GitHubApp.NewInstallationID == nil && len(resp.SCM.MatchingSecretKeys) == 0 && len(resp.SCM.ExpectedSecretKeys) > 0 {
		steps = append(steps, fmt.Sprintf("Configure HTTPS credential secret: scion hub secret set %s <token>", resp.SCM.ExpectedSecretKeys[len(resp.SCM.ExpectedSecretKeys)-1]))
	}
	if len(steps) > 0 {
		_, _ = fmt.Fprintln(w, "\nNext steps:")
		for _, s := range steps {
			_, _ = fmt.Fprintf(w, "  - %s\n", s)
		}
	}
}

func init() {
	projectSetRemoteCmd.Flags().StringVar(&setRemoteDefaultBranch, "default-branch", "", "Update the project's default branch (empty string resets to main)")
	projectSetRemoteCmd.Flags().BoolVar(&setRemoteDryRun, "dry-run", false, "Preview the impact of changing the git remote without applying changes")
	projectSetRemoteCmd.Flags().BoolVar(&setRemoteNoReconcileAgents, "no-reconcile-agents", false, "Leave existing agents' stored clone URLs unchanged")
	projectSetRemoteCmd.Flags().Int64Var(&setRemoteGitHubInstallationID, "github-installation-id", 0, "Hub-admin only: atomically bind a GitHub App installation for the new remote")
	projectSetRemoteCmd.Flags().BoolVarP(&autoConfirm, "yes", "y", false, "Skip interactive confirmation prompt (required when stdin is not a terminal)")
	projectCmd.AddCommand(projectSetRemoteCmd)
}
