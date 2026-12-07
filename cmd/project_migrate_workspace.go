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
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Exit codes for 'scion project migrate-workspace' (ptone/scion#10857).
const (
	exitCodeMigrationPreflightBlocked      = 2
	exitCodeMigrationCompletedWithWarnings = 3
	exitCodeMigrationFailed                = 4
	exitCodeMigrationNeedsAttention        = 5

	defaultWorkspaceMigrationPollInterval = 1 * time.Second
	workspaceMigrationDefaultPreserveAs   = "orig-workspace"
)

var (
	migrateWorkspaceTo               string
	migrateWorkspaceGitRemote        string
	migrateWorkspaceBranch           string
	migrateWorkspacePreserveAs       string
	migrateWorkspaceReincarnate      string
	migrateWorkspaceReincarnateStale bool
	migrateWorkspaceDryRun           bool
	migrateWorkspaceNoWait           bool
)

// resolveProjectForWorkspaceMigration returns the Hub client and resolved
// project ID for 'scion project migrate-workspace'. Overridden in tests.
var resolveProjectForWorkspaceMigration = resolveLinkedProjectForSA

// workspaceMigrationIsTerminal reports whether stdin is an interactive TTY.
// Overridden in tests.
var workspaceMigrationIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// workspaceMigrationExitError carries a specific non-zero exit code for
// workspace migration outcomes. When wrapped is non-nil (e.g. jsonReportedError),
// Unwrap exposes it so Execute() suppresses duplicate stderr banners while still
// exiting with code.
type workspaceMigrationExitError struct {
	code    int
	msg     string
	wrapped error
}

func (e *workspaceMigrationExitError) Error() string { return e.msg }
func (e *workspaceMigrationExitError) ExitCode() int { return e.code }
func (e *workspaceMigrationExitError) Unwrap() error { return e.wrapped }

func newWorkspaceMigrationExitError(code int, msg string, jsonReported bool) error {
	var wrapped error
	if jsonReported {
		wrapped = &jsonReportedError{msg: msg}
	}
	return &workspaceMigrationExitError{code: code, msg: msg, wrapped: wrapped}
}

type workspaceMigrationOptions struct {
	targetMode       string
	gitRemote        string
	branch           string
	preserveAs       string
	reincarnate      string
	reincarnateSet   bool
	reincarnateStale bool
	dryRun           bool
	yes              bool
	noWait           bool
	jsonOutput       bool
	interactive      bool
	pollInterval     time.Duration
}

type workspaceMigrationIO struct {
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
	confirm func(prompt string) (bool, error)
}

var projectMigrateWorkspaceCmd = &cobra.Command{
	Use:   "migrate-workspace",
	Short: "Migrate a shared-workspace project to clone-per-agent",
	Long: `Migrate a hub-managed shared-workspace project in place to clone-per-agent.

The existing shared workspace is preserved unchanged as a shared directory
(default: orig-workspace, mounted at /scion-volumes/orig-workspace). Running
agents keep working on the preserved workspace until their next restart; new
and restarted agents receive a fresh git clone of the configured remote.

By default this command runs preflight checks, prints the preflight table,
asks for confirmation (unless --yes is passed), starts the migration, and
polls until a terminal state is reached (unless --no-wait is passed).

Use --reincarnate-stale after a completed migration to batch-reincarnate
running agents that are still mounted on the old workspace.

Exit codes:
  0  Migration completed (or accepted with --no-wait, or --dry-run with no blocks)
  1  General error (invalid flags, auth/network failure, experiment disabled)
  2  Preflight blocked (HTTP 409 or blocking check during --dry-run)
  3  Migration completed with warnings (completed_with_warnings)
  4  Migration failed and rolled back (failed)
  5  Migration needs admin attention (needs_attention)

Examples:
  scion project migrate-workspace --to clone-per-agent --git-remote https://github.com/org/repo --dry-run
  scion project migrate-workspace --to clone-per-agent --git-remote https://github.com/org/repo --yes
  scion project migrate-workspace --to clone-per-agent --git-remote https://github.com/org/repo --reincarnate running --yes
  scion project migrate-workspace --reincarnate-stale --yes`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		opts := workspaceMigrationOptions{
			targetMode:       strings.TrimSpace(migrateWorkspaceTo),
			gitRemote:        strings.TrimSpace(migrateWorkspaceGitRemote),
			branch:           strings.TrimSpace(migrateWorkspaceBranch),
			preserveAs:       strings.TrimSpace(migrateWorkspacePreserveAs),
			reincarnate:      strings.TrimSpace(migrateWorkspaceReincarnate),
			reincarnateSet:   cmd.Flags().Changed("reincarnate"),
			reincarnateStale: migrateWorkspaceReincarnateStale,
			dryRun:           migrateWorkspaceDryRun,
			yes:              autoConfirm,
			noWait:           migrateWorkspaceNoWait,
			jsonOutput:       isJSONOutput(),
			interactive:      workspaceMigrationIsTerminal(),
			pollInterval:     defaultWorkspaceMigrationPollInterval,
		}
		if err := validateWorkspaceMigrationOptions(opts); err != nil {
			return asUsageError(err)
		}

		client, projectID, err := resolveProjectForWorkspaceMigration()
		if err != nil {
			return err
		}

		mio := workspaceMigrationIO{
			in:     cmd.InOrStdin(),
			out:    cmd.OutOrStdout(),
			errOut: cmd.ErrOrStderr(),
		}
		mio.confirm = func(prompt string) (bool, error) {
			return promptWorkspaceMigrationConfirm(mio.in, mio.errOut, prompt)
		}

		return runProjectMigrateWorkspace(cmd.Context(), client.Projects(), projectID, opts, mio)
	},
}

func validateWorkspaceMigrationOptions(opts workspaceMigrationOptions) error {
	if opts.reincarnateStale {
		if opts.dryRun {
			return errors.New("--dry-run cannot be combined with --reincarnate-stale")
		}
		if opts.targetMode != "" {
			return errors.New("--to cannot be combined with --reincarnate-stale")
		}
		if opts.gitRemote != "" {
			return errors.New("--git-remote cannot be combined with --reincarnate-stale")
		}
		if opts.branch != "" {
			return errors.New("--branch cannot be combined with --reincarnate-stale")
		}
		if opts.preserveAs != "" {
			return errors.New("--preserve-as cannot be combined with --reincarnate-stale")
		}
		if opts.reincarnateSet {
			switch opts.reincarnate {
			case "running", "all":
			default:
				return fmt.Errorf("invalid --reincarnate value %q with --reincarnate-stale (must be running or all)", opts.reincarnate)
			}
		}
		return nil
	}

	if opts.targetMode == "" {
		return errors.New("--to is required (supported value: clone-per-agent)")
	}
	if opts.targetMode != "clone-per-agent" {
		return fmt.Errorf("unsupported --to value %q (only clone-per-agent is supported)", opts.targetMode)
	}
	switch opts.reincarnate {
	case "", "none", "running", "all":
	default:
		return fmt.Errorf("invalid --reincarnate value %q (must be none, running, or all)", opts.reincarnate)
	}
	return nil
}

func runProjectMigrateWorkspace(ctx context.Context, projects hubclient.ProjectService, projectID string, opts workspaceMigrationOptions, mio workspaceMigrationIO) error {
	if opts.pollInterval <= 0 {
		opts.pollInterval = defaultWorkspaceMigrationPollInterval
	}
	if opts.reincarnateStale {
		return runProjectMigrateWorkspaceReincarnateStale(ctx, projects, projectID, opts, mio)
	}

	reincarnate := opts.reincarnate
	if reincarnate == "" {
		reincarnate = "none"
	}

	dryReq := &hubclient.StartWorkspaceMigrationRequest{
		TargetMode:    opts.targetMode,
		GitRemote:     opts.gitRemote,
		DefaultBranch: opts.branch,
		PreserveAs:    opts.preserveAs,
		Reincarnate:   reincarnate,
		DryRun:        true,
	}

	dryResp, err := projects.StartWorkspaceMigration(ctx, projectID, dryReq)
	if err != nil {
		return handleWorkspaceMigrationError(err, opts.jsonOutput, mio.out, false)
	}

	if opts.dryRun {
		if opts.jsonOutput {
			if err := writeJSONTo(mio.out, dryResp); err != nil {
				return err
			}
		} else {
			printPreflightTable(mio.out, dryResp.Preflight)
		}
		if blockCode := firstPreflightBlockCode(dryResp.Preflight); blockCode != "" {
			return newWorkspaceMigrationExitError(
				exitCodeMigrationPreflightBlocked,
				fmt.Sprintf("workspace migration preflight blocked (%s)", blockCode),
				opts.jsonOutput,
			)
		}
		return nil
	}

	// Print the preflight table before asking for confirmation (and in non-JSON
	// mode even with --yes so warnings remain visible).
	if !opts.jsonOutput {
		printPreflightTable(mio.out, dryResp.Preflight)
	}

	if blockCode := firstPreflightBlockCode(dryResp.Preflight); blockCode != "" {
		if opts.jsonOutput {
			if err := writeJSONTo(mio.out, map[string]any{
				"code":      blockCode,
				"preflight": dryResp.Preflight,
			}); err != nil {
				return err
			}
		}
		return newWorkspaceMigrationExitError(
			exitCodeMigrationPreflightBlocked,
			fmt.Sprintf("workspace migration preflight blocked (%s)", blockCode),
			opts.jsonOutput,
		)
	}

	if !opts.yes {
		if opts.jsonOutput || !opts.interactive {
			return errors.New("confirmation required: pass --yes to migrate workspace non-interactively")
		}
		preserveAs := opts.preserveAs
		if preserveAs == "" && dryResp.Migration != nil && dryResp.Migration.PreserveAs != "" {
			preserveAs = dryResp.Migration.PreserveAs
		}
		if preserveAs == "" {
			preserveAs = workspaceMigrationDefaultPreserveAs
		}
		prompt := fmt.Sprintf("Migrate project workspace to %s (preserving current workspace as %s)? [y/N]: ",
			singleLine(opts.targetMode), singleLine(preserveAs))
		ok, confirmErr := mio.confirm(prompt)
		if confirmErr != nil {
			return confirmErr
		}
		if !ok {
			_, _ = fmt.Fprintln(mio.out, "Migration cancelled.")
			return nil
		}
	}

	startReq := &hubclient.StartWorkspaceMigrationRequest{
		TargetMode:    opts.targetMode,
		GitRemote:     opts.gitRemote,
		DefaultBranch: opts.branch,
		PreserveAs:    opts.preserveAs,
		Reincarnate:   reincarnate,
		DryRun:        false,
	}

	startResp, err := projects.StartWorkspaceMigration(ctx, projectID, startReq)
	if err != nil {
		return handleWorkspaceMigrationError(err, opts.jsonOutput, mio.out, false)
	}

	mig := startResp.Migration
	if opts.noWait {
		if opts.jsonOutput {
			return writeJSONTo(mio.out, mig)
		}
		printMigrationAccepted(mio.out, mig)
		return nil
	}

	if mig != nil && isTerminalWorkspaceMigrationState(mig.State) {
		return finishWorkspaceMigration(mig, opts.jsonOutput, mio.out)
	}

	return pollWorkspaceMigration(ctx, projects, projectID, mig, opts, mio.out)
}

func runProjectMigrateWorkspaceReincarnateStale(ctx context.Context, projects hubclient.ProjectService, projectID string, opts workspaceMigrationOptions, mio workspaceMigrationIO) error {
	latest, err := projects.GetLatestWorkspaceMigration(ctx, projectID)
	if err != nil {
		return handleWorkspaceMigrationError(err, opts.jsonOutput, mio.out, true)
	}

	switch latest.State {
	case hubclient.WorkspaceMigrationStateReincarnating:
		if opts.noWait {
			if opts.jsonOutput {
				return writeJSONTo(mio.out, latest)
			}
			_, _ = fmt.Fprintf(mio.out, "Batch reincarnation is already in progress for migration %s (state: %s).\n",
				singleLine(latest.ID), singleLine(latest.State))
			return nil
		}
		if !opts.jsonOutput {
			_, _ = fmt.Fprintf(mio.out, "Batch reincarnation is already in progress for migration %s; following progress.\n",
				singleLine(latest.ID))
		}
		return pollWorkspaceMigration(ctx, projects, projectID, latest, opts, mio.out)
	case hubclient.WorkspaceMigrationStateCompleted,
		hubclient.WorkspaceMigrationStateCompletedWithWarnings:
	default:
		return fmt.Errorf("latest workspace migration %s is in state %q and cannot run post-commit reincarnation", singleLine(latest.ID), singleLine(latest.State))
	}

	scope := "running"
	if opts.reincarnateSet && opts.reincarnate != "" {
		scope = opts.reincarnate
	}

	if scope == "running" && latest.StaleAgentCount == 0 {
		if opts.jsonOutput {
			return writeJSONTo(mio.out, latest)
		}
		_, _ = fmt.Fprintln(mio.out, "No running agents are still on the old workspace.")
		return nil
	}

	if !opts.yes {
		if opts.jsonOutput || !opts.interactive {
			return errors.New("confirmation required: pass --yes to reincarnate agents non-interactively")
		}
		prompt := reincarnateStaleConfirmPrompt(scope, latest)
		ok, confirmErr := mio.confirm(prompt)
		if confirmErr != nil {
			return confirmErr
		}
		if !ok {
			_, _ = fmt.Fprintln(mio.out, "Reincarnation cancelled.")
			return nil
		}
	}

	mig, err := projects.ReincarnateWorkspaceMigration(ctx, projectID, latest.ID, &hubclient.ReincarnateWorkspaceMigrationRequest{
		Scope: scope,
	})
	if err != nil {
		return handleWorkspaceMigrationError(err, opts.jsonOutput, mio.out, false)
	}

	if opts.noWait {
		if opts.jsonOutput {
			return writeJSONTo(mio.out, mig)
		}
		printMigrationAccepted(mio.out, mig)
		return nil
	}

	if mig != nil && isTerminalWorkspaceMigrationState(mig.State) {
		return finishWorkspaceMigration(mig, opts.jsonOutput, mio.out)
	}

	return pollWorkspaceMigration(ctx, projects, projectID, mig, opts, mio.out)
}

func reincarnateStaleConfirmPrompt(scope string, latest *hubclient.WorkspaceMigration) string {
	if scope == "running" && latest != nil && latest.StaleAgentCount > 0 {
		if len(latest.StaleAgentIDs) > 0 {
			return fmt.Sprintf("Reincarnate %d stale running agent(s) (%s) from migration %s onto clone-per-agent workspaces? [y/N]: ",
				latest.StaleAgentCount, singleLine(strings.Join(latest.StaleAgentIDs, ", ")), singleLine(latest.ID))
		}
		return fmt.Sprintf("Reincarnate %d stale running agent(s) from migration %s onto clone-per-agent workspaces? [y/N]: ",
			latest.StaleAgentCount, singleLine(latest.ID))
	}
	return fmt.Sprintf("Reincarnate %s agents from migration %s onto clone-per-agent workspaces? [y/N]: ",
		singleLine(scope), singleLine(latest.ID))
}

func pollWorkspaceMigration(ctx context.Context, projects hubclient.ProjectService, projectID string, initial *hubclient.WorkspaceMigration, opts workspaceMigrationOptions, out io.Writer) error {
	lastKey := ""
	if initial != nil && !opts.jsonOutput {
		lastKey = printMigrationProgress(out, initial, lastKey)
	}

	ticker := time.NewTicker(opts.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			mig, err := projects.GetLatestWorkspaceMigration(ctx, projectID)
			if err != nil {
				return handleWorkspaceMigrationError(err, opts.jsonOutput, out, true)
			}
			if !opts.jsonOutput {
				lastKey = printMigrationProgress(out, mig, lastKey)
			}
			if isTerminalWorkspaceMigrationState(mig.State) {
				return finishWorkspaceMigration(mig, opts.jsonOutput, out)
			}
		}
	}
}

func finishWorkspaceMigration(mig *hubclient.WorkspaceMigration, jsonOutput bool, out io.Writer) error {
	if jsonOutput {
		if err := writeJSONTo(out, mig); err != nil {
			return err
		}
	} else {
		printMigrationSummary(out, mig)
	}

	switch mig.State {
	case hubclient.WorkspaceMigrationStateCompleted:
		return nil
	case hubclient.WorkspaceMigrationStateCompletedWithWarnings:
		msg := "workspace migration completed with warnings"
		if mig.ErrorCode != "" {
			msg = fmt.Sprintf("workspace migration completed with warnings (%s)", singleLine(mig.ErrorCode))
		}
		return newWorkspaceMigrationExitError(
			exitCodeMigrationCompletedWithWarnings,
			msg,
			jsonOutput,
		)
	case hubclient.WorkspaceMigrationStateFailed:
		msg := "workspace migration failed"
		if mig.ErrorCode != "" {
			msg = fmt.Sprintf("workspace migration failed (%s)", singleLine(mig.ErrorCode))
		}
		return newWorkspaceMigrationExitError(exitCodeMigrationFailed, msg, jsonOutput)
	case hubclient.WorkspaceMigrationStateNeedsAttention:
		msg := "workspace migration needs admin attention"
		if mig.ErrorCode != "" {
			msg = fmt.Sprintf("workspace migration needs admin attention (%s)", singleLine(mig.ErrorCode))
		}
		return newWorkspaceMigrationExitError(exitCodeMigrationNeedsAttention, msg, jsonOutput)
	default:
		return fmt.Errorf("workspace migration ended in unexpected state %q", mig.State)
	}
}

func handleWorkspaceMigrationError(err error, jsonOutput bool, out io.Writer, isLatestLookup bool) error {
	var preflightErr *hubclient.WorkspaceMigrationPreflightError
	if errors.As(err, &preflightErr) {
		if jsonOutput {
			if writeErr := writeJSONTo(out, preflightErr); writeErr != nil {
				return writeErr
			}
		} else {
			printPreflightTable(out, preflightErr.Preflight)
		}
		return newWorkspaceMigrationExitError(exitCodeMigrationPreflightBlocked, preflightErr.Error(), jsonOutput)
	}

	if apiclient.IsNotFoundError(err) {
		var apiErr *apiclient.APIError
		msg := ""
		if errors.As(err, &apiErr) {
			msg = strings.ToLower(apiErr.Message)
		}
		if strings.Contains(msg, "project") {
			return errors.New("project not found on Hub")
		}
		if strings.Contains(msg, "workspace migration") {
			if isLatestLookup {
				return errors.New("no workspace migration found for this project")
			}
			return errors.New("workspace migration not found on Hub")
		}
		return errors.New("workspace migration is not enabled on this Hub (experiment hub.workspace_migration is off)")
	}

	return wrapHubError(err)
}

func isTerminalWorkspaceMigrationState(state string) bool {
	switch state {
	case hubclient.WorkspaceMigrationStateCompleted,
		hubclient.WorkspaceMigrationStateCompletedWithWarnings,
		hubclient.WorkspaceMigrationStateFailed,
		hubclient.WorkspaceMigrationStateNeedsAttention:
		return true
	default:
		return false
	}
}

func firstPreflightBlockCode(checks []hubclient.WorkspaceMigrationPreflightCheck) string {
	for _, c := range checks {
		if c.Status == hubclient.WorkspaceMigrationCheckBlock {
			if c.Check != "" {
				return c.Check
			}
			return "blocked"
		}
	}
	return ""
}

func printPreflightTable(out io.Writer, checks []hubclient.WorkspaceMigrationPreflightCheck) {
	if len(checks) == 0 {
		_, _ = fmt.Fprintln(out, "Preflight checks: all clear (no warnings or blocks).")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATUS\tCHECK\tDETAIL")
	for _, c := range checks {
		status := strings.ToUpper(singleLine(c.Status))
		if status == "" {
			status = "UNKNOWN"
		}
		check := singleLine(c.Check)
		if check == "" {
			check = "(unknown)"
		}
		detail := singleLine(c.Detail)
		if len(c.Agents) > 0 {
			agentsStr := strings.Join(c.Agents, ", ")
			if detail == "" {
				detail = fmt.Sprintf("agents: %s", singleLine(agentsStr))
			} else if !strings.Contains(detail, agentsStr) {
				detail = fmt.Sprintf("%s (agents: %s)", detail, singleLine(agentsStr))
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", status, check, detail)
	}
	_ = tw.Flush()
}

func printMigrationAccepted(out io.Writer, mig *hubclient.WorkspaceMigration) {
	if mig == nil {
		_, _ = fmt.Fprintln(out, "Workspace migration accepted.")
		return
	}
	_, _ = fmt.Fprintf(out, "Workspace migration %s accepted (state: %s).\n", singleLine(mig.ID), singleLine(mig.State))
}

func countReincarnationProgress(reincarnations []hubclient.WorkspaceMigrationReincarnation) (done, total int) {
	total = len(reincarnations)
	for _, r := range reincarnations {
		if r.Outcome != "" && r.Outcome != hubclient.WorkspaceMigrationReincarnationOutcomePending {
			done++
		}
	}
	return done, total
}

func printMigrationProgress(out io.Writer, mig *hubclient.WorkspaceMigration, lastKey string) string {
	if mig == nil {
		return lastKey
	}
	done, total := countReincarnationProgress(mig.Reincarnations)
	key := fmt.Sprintf("%s|%s|%d/%d", mig.State, mig.Step, done, total)
	if key == lastKey {
		return lastKey
	}
	line := fmt.Sprintf("Migration %s: %s", singleLine(mig.ID), singleLine(mig.State))
	if mig.Step != "" && mig.Step != mig.State {
		line += fmt.Sprintf(" (%s)", singleLine(mig.Step))
	}
	if mig.State == hubclient.WorkspaceMigrationStateReincarnating && total > 0 {
		line += fmt.Sprintf(" [%d/%d agent(s) processed]", done, total)
	}
	_, _ = fmt.Fprintln(out, line)
	return key
}

func printMigrationSummary(out io.Writer, mig *hubclient.WorkspaceMigration) {
	if mig == nil {
		return
	}
	preserveAs := mig.PreserveAs
	if preserveAs == "" {
		preserveAs = workspaceMigrationDefaultPreserveAs
	}
	switch mig.State {
	case hubclient.WorkspaceMigrationStateCompleted:
		_, _ = fmt.Fprintf(out, "Workspace migration %s completed.\n", singleLine(mig.ID))
		if mig.ToMode != "" {
			_, _ = fmt.Fprintf(out, "  Mode:               %s\n", singleLine(mig.ToMode))
		}
		if mig.GitRemote != "" {
			_, _ = fmt.Fprintf(out, "  Git Remote:         %s\n", singleLine(mig.GitRemote))
		}
		if mig.DefaultBranch != "" {
			_, _ = fmt.Fprintf(out, "  Default Branch:     %s\n", singleLine(mig.DefaultBranch))
		}
		_, _ = fmt.Fprintf(out, "  Preserved Workspace: /scion-volumes/%s\n", singleLine(preserveAs))
		if len(mig.Reincarnations) > 0 {
			_, _ = fmt.Fprintf(out, "  Reincarnations:     %d agent(s)\n", len(mig.Reincarnations))
			if hasNonCompletedReincarnation(mig.Reincarnations) {
				printReincarnationTable(out, mig.Reincarnations)
			}
		}
	case hubclient.WorkspaceMigrationStateCompletedWithWarnings:
		_, _ = fmt.Fprintf(out, "Workspace migration %s completed with warnings (project is migrated; preserved workspace at /scion-volumes/%s).\n",
			singleLine(mig.ID), singleLine(preserveAs))
		if mig.ErrorCode != "" {
			_, _ = fmt.Fprintf(out, "  Error Code:   %s\n", singleLine(mig.ErrorCode))
		}
		if mig.ErrorDetail != "" {
			_, _ = fmt.Fprintf(out, "  Error Detail: %s\n", singleLine(mig.ErrorDetail))
		}
		if mig.ErrorCode == "reincarnate_requires_user" {
			_, _ = fmt.Fprintln(out, "  Next Step:    run 'scion project migrate-workspace --reincarnate-stale' to reincarnate agents still on the old workspace.")
		}
		if len(mig.Reincarnations) > 0 {
			printReincarnationTable(out, mig.Reincarnations)
		}
	case hubclient.WorkspaceMigrationStateFailed:
		_, _ = fmt.Fprintf(out, "Workspace migration %s failed.\n", singleLine(mig.ID))
		if mig.ErrorCode != "" {
			_, _ = fmt.Fprintf(out, "  Error Code:   %s\n", singleLine(mig.ErrorCode))
		}
		if mig.ErrorDetail != "" {
			_, _ = fmt.Fprintf(out, "  Error Detail: %s\n", singleLine(mig.ErrorDetail))
		}
	case hubclient.WorkspaceMigrationStateNeedsAttention:
		_, _ = fmt.Fprintf(out, "Workspace migration %s needs admin attention (migration claim is still held).\n", singleLine(mig.ID))
		if mig.ErrorCode != "" {
			_, _ = fmt.Fprintf(out, "  Error Code:   %s\n", singleLine(mig.ErrorCode))
		}
		if mig.ErrorDetail != "" {
			_, _ = fmt.Fprintf(out, "  Error Detail: %s\n", singleLine(mig.ErrorDetail))
		}
	}
}

func hasNonCompletedReincarnation(reincarnations []hubclient.WorkspaceMigrationReincarnation) bool {
	for _, r := range reincarnations {
		if r.Outcome != hubclient.WorkspaceMigrationReincarnationOutcomeCompleted {
			return true
		}
	}
	return false
}

func printReincarnationTable(out io.Writer, reincarnations []hubclient.WorkspaceMigrationReincarnation) {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "AGENT\tOUTCOME\tREINCARNATION\tDETAIL")
	for _, r := range reincarnations {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			singleLine(r.AgentID), singleLine(r.Outcome), singleLine(r.ReincarnationID), singleLine(r.Detail))
	}
	_ = tw.Flush()
}

func promptWorkspaceMigrationConfirm(in io.Reader, errOut io.Writer, prompt string) (bool, error) {
	_, _ = fmt.Fprint(errOut, prompt)
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

func init() {
	projectMigrateWorkspaceCmd.Flags().StringVar(&migrateWorkspaceTo, "to", "", "Target workspace mode (clone-per-agent)")
	projectMigrateWorkspaceCmd.Flags().StringVar(&migrateWorkspaceGitRemote, "git-remote", "", "Git remote URL for the migrated project")
	projectMigrateWorkspaceCmd.Flags().StringVar(&migrateWorkspaceBranch, "branch", "", "Default branch name (optional; resolved by Hub if omitted)")
	projectMigrateWorkspaceCmd.Flags().StringVar(&migrateWorkspacePreserveAs, "preserve-as", "", "Shared directory name to preserve the existing workspace as (default: orig-workspace)")
	projectMigrateWorkspaceCmd.Flags().StringVar(&migrateWorkspaceReincarnate, "reincarnate", "none", "Post-commit batch reincarnation scope: none, running, or all")
	projectMigrateWorkspaceCmd.Flags().BoolVar(&migrateWorkspaceReincarnateStale, "reincarnate-stale", false, "Reincarnate agents still on the old workspace from the latest completed migration")
	projectMigrateWorkspaceCmd.Flags().BoolVar(&migrateWorkspaceDryRun, "dry-run", false, "Run preflight checks and print the preflight table without migrating")
	projectMigrateWorkspaceCmd.Flags().BoolVar(&migrateWorkspaceNoWait, "no-wait", false, "Return immediately after the migration is accepted without polling for completion")

	projectCmd.AddCommand(projectMigrateWorkspaceCmd)
}
