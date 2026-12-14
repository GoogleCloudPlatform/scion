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
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	setRemoteDefaultBranch        string
	setRemoteDryRun               bool
	setRemoteNoReconcileAgents    bool
	setRemoteGitHubInstallationID int64
	setRemoteUpdateLocal          bool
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
	updateLocal          bool
	localDir             string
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
  scion project set-remote https://gitlab.com/acme/widgets.git --default-branch main --dry-run
  scion project set-remote https://gitlab.com/acme/widgets.git --update-local --yes`,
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
			updateLocal:          setRemoteUpdateLocal,
			localDir:             resolveLocalDirForSetRemote(projectPath),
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
		if opts.updateLocal {
			printSetRemoteLocalPreview(ctx, sio.out, opts.localDir, projectID, resp)
		}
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
		if opts.updateLocal {
			printSetRemoteLocalPreview(ctx, sio.out, opts.localDir, projectID, preview)
		}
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
		if err := writeSetRemoteJSON(sio.out, resp); err != nil {
			return err
		}
		if opts.updateLocal && resp.Applied {
			if _, err := applySetRemoteUpdateLocal(ctx, opts.localDir, projectID, resp); err != nil {
				return err
			}
		}
		return nil
	}
	printSetRemoteImpact(sio.out, resp, false)
	localUpdated := false
	if opts.updateLocal && resp.Applied {
		repoRoot, err := applySetRemoteUpdateLocal(ctx, opts.localDir, projectID, resp)
		if err != nil {
			printSetRemoteNextSteps(sio.out, resp, false)
			return err
		}
		localUpdated = true
		_, _ = fmt.Fprintf(sio.out, "  Local checkout updated: %s (origin -> %s)\n", repoRoot, resp.Next.CloneURL)
	}
	printSetRemoteNextSteps(sio.out, resp, localUpdated)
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

func printSetRemoteNextSteps(w io.Writer, resp *hubclient.UpdateProjectGitRemoteResponse, localUpdated bool) {
	var steps []string
	if !localUpdated && resp.Workspace.SharingMode == "worktree-per-agent" && (resp.Workspace.ProjectType == "linked" || resp.Workspace.LocalCheckoutPath != "") {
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
	projectSetRemoteCmd.Flags().BoolVar(&setRemoteUpdateLocal, "update-local", false, "Update the local git checkout's 'origin' remote after the Hub update succeeds")
	projectSetRemoteCmd.Flags().BoolVarP(&autoConfirm, "yes", "y", false, "Skip interactive confirmation prompt (required when stdin is not a terminal)")
	projectCmd.AddCommand(projectSetRemoteCmd)
}

func resolveLocalDirForSetRemote(explicitProjectPath string) string {
	p := strings.TrimSpace(explicitProjectPath)
	if p == "" {
		return ""
	}
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() {
		return ""
	}
	if filepath.Base(filepath.Clean(p)) == config.DotScion {
		return filepath.Dir(filepath.Clean(p))
	}
	return p
}

type localCheckoutMatch struct {
	repoRoot string
	reason   string
	matched  bool
}

func inspectLocalCheckoutForSetRemote(
	ctx context.Context,
	localDir string,
	projectID string,
	resp *hubclient.UpdateProjectGitRemoteResponse,
) localCheckoutMatch {
	startDir := localDir
	if startDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return localCheckoutMatch{reason: fmt.Sprintf("failed to determine current working directory: %v", err)}
		}
		startDir = wd
	}

	topCmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	topCmd.Dir = startDir
	topOut, err := topCmd.CombinedOutput()
	if err != nil {
		return localCheckoutMatch{reason: fmt.Sprintf("%s is not inside a git repository", startDir)}
	}
	repoRoot := strings.TrimSpace(string(topOut))
	if repoRoot == "" {
		return localCheckoutMatch{reason: fmt.Sprintf("could not determine git repository root for %s", startDir)}
	}

	scionDir := filepath.Join(repoRoot, config.DotScion)
	info, err := os.Lstat(scionDir)
	if err != nil || !info.IsDir() {
		return localCheckoutMatch{
			repoRoot: repoRoot,
			reason:   fmt.Sprintf("no local %s project directory found in git checkout %s", config.DotScion, repoRoot),
		}
	}

	targetIDs := map[string]bool{}
	if projectID != "" {
		targetIDs[projectID] = true
	}
	if resp != nil && resp.Project != nil && resp.Project.ID != "" {
		targetIDs[resp.Project.ID] = true
	}

	// Check explicit Hub project ID recorded in this project's own settings
	// (isolated from global settings merge).
	localHubProjectID := ""
	ownSettingsDir := config.GetProjectConfigDir(scionDir)
	if localSettings, err := config.LoadProjectSettingsFromDir(ownSettingsDir); err == nil && localSettings != nil {
		localHubProjectID = strings.TrimSpace(localSettings.GetHubProjectID())
	}
	if localHubProjectID == "" && ownSettingsDir != scionDir {
		if inRepoSettings, err := config.LoadProjectSettingsFromDir(scionDir); err == nil && inRepoSettings != nil {
			localHubProjectID = strings.TrimSpace(inRepoSettings.GetHubProjectID())
		}
	}
	if localHubProjectID != "" {
		if targetIDs[localHubProjectID] {
			return localCheckoutMatch{repoRoot: repoRoot, matched: true}
		}
		return localCheckoutMatch{
			repoRoot: repoRoot,
			reason:   fmt.Sprintf("local %s project at %s is linked to project %q, not %q", config.DotScion, repoRoot, localHubProjectID, projectID),
		}
	}

	// Check .scion/project-id marker file.
	if localFileID, err := config.ReadProjectID(scionDir); err == nil && strings.TrimSpace(localFileID) != "" {
		localFileID = strings.TrimSpace(localFileID)
		if targetIDs[localFileID] {
			return localCheckoutMatch{repoRoot: repoRoot, matched: true}
		}
		return localCheckoutMatch{
			repoRoot: repoRoot,
			reason:   fmt.Sprintf("local %s project at %s has project ID %q, not %q", config.DotScion, repoRoot, localFileID, projectID),
		}
	}

	// Fall back to slug or normalized previous/next remote match when no local
	// project ID is recorded.
	localSlug := config.GetProjectName(scionDir)
	if resp != nil && resp.Project != nil && resp.Project.Slug != "" && strings.EqualFold(localSlug, resp.Project.Slug) {
		return localCheckoutMatch{repoRoot: repoRoot, matched: true}
	}

	originCmd := exec.CommandContext(ctx, "git", "remote", "get-url", "origin")
	originCmd.Dir = repoRoot
	originOut, originErr := originCmd.Output()
	localOriginNorm := ""
	if originErr == nil {
		localOriginNorm = util.NormalizeGitRemote(strings.TrimSpace(string(originOut)))
	}
	if resp != nil && localOriginNorm != "" {
		prevNorm := util.NormalizeGitRemote(resp.Previous.GitRemote)
		if prevNorm == "" {
			prevNorm = util.NormalizeGitRemote(resp.Previous.CloneURL)
		}
		nextNorm := util.NormalizeGitRemote(resp.Next.GitRemote)
		if nextNorm == "" {
			nextNorm = util.NormalizeGitRemote(resp.Next.CloneURL)
		}
		if (prevNorm != "" && localOriginNorm == prevNorm) || (nextNorm != "" && localOriginNorm == nextNorm) {
			return localCheckoutMatch{repoRoot: repoRoot, matched: true}
		}
	}

	return localCheckoutMatch{
		repoRoot: repoRoot,
		reason:   fmt.Sprintf("local %s project at %s (slug %q, origin %q) does not match updated project %q", config.DotScion, repoRoot, localSlug, localOriginNorm, projectID),
	}
}

func printSetRemoteLocalPreview(
	ctx context.Context,
	w io.Writer,
	localDir string,
	projectID string,
	resp *hubclient.UpdateProjectGitRemoteResponse,
) {
	m := inspectLocalCheckoutForSetRemote(ctx, localDir, projectID, resp)
	if m.matched {
		_, _ = fmt.Fprintf(w, "  Local checkout (--update-local): matched %s; will run 'git remote set-url origin %s' on apply\n", m.repoRoot, resp.Next.CloneURL)
	} else {
		_, _ = fmt.Fprintf(w, "  Local checkout (--update-local): not matched (%s); local origin will not be updated\n", m.reason)
	}
}

func applySetRemoteUpdateLocal(
	ctx context.Context,
	localDir string,
	projectID string,
	resp *hubclient.UpdateProjectGitRemoteResponse,
) (string, error) {
	newCloneURL := strings.TrimSpace(resp.Next.CloneURL)
	if newCloneURL == "" || strings.HasPrefix(newCloneURL, "-") {
		return "", fmt.Errorf("hub git remote was updated, but --update-local cannot apply invalid clone URL %q", resp.Next.CloneURL)
	}
	m := inspectLocalCheckoutForSetRemote(ctx, localDir, projectID, resp)
	if !m.matched {
		return "", fmt.Errorf("hub git remote was updated, but --update-local refused to modify local git config: %s; update your checkout manually with: git remote set-url origin %s", m.reason, newCloneURL)
	}

	setCmd := exec.CommandContext(ctx, "git", "remote", "set-url", "origin", newCloneURL)
	setCmd.Dir = m.repoRoot
	out, err := setCmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return "", fmt.Errorf("hub git remote was updated, but --update-local failed to run 'git remote set-url origin %s' in %s: %w (%s); run manually: git remote set-url origin %s", newCloneURL, m.repoRoot, err, detail, newCloneURL)
		}
		return "", fmt.Errorf("hub git remote was updated, but --update-local failed to run 'git remote set-url origin %s' in %s: %w; run manually: git remote set-url origin %s", newCloneURL, m.repoRoot, err, newCloneURL)
	}
	return m.repoRoot, nil
}
