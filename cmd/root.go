/*
Copyright © 2025 NAME HERE <EMAIL ADDRESS>
*/
package cmd

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strings"

	"github.com/GoogleCloudPlatform/scion/cmd/internal/cliutil"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	projectPath    string
	globalMode     bool
	profile        string
	outputFormat   string
	outputJSONFlag bool   // --json: alias for --format json
	hubEndpoint    string // Hub API endpoint override
	noHub          bool   // Removed --no-hub flag (hidden; any use fails with errNoHubRemoved)
	autoConfirm    bool   // Auto-confirm prompts (--yes flag)
	nonInteractive bool   // Full non-interactive mode (implies --yes, errors on ambiguous prompts)
	autoHelp       = true // Default to true, updated in PersistentPreRunE
	debugMode      bool   // Enable debug output
	displayTZ      string // --tz: IANA zone for human-readable time output
	displayUTC     bool   // --utc: show human-readable times in UTC
)

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "scion",
	Short: "A container-based orchestration tool for managing concurrent LLM agents",
	Long: `Scion is a container-based orchestration tool for managing
concurrent LLM agents. It enables parallel execution of specialized
sub-agents with isolated identities, credentials, and workspaces.

Use --non-interactive for scripted/automated usage. This implies --yes
and causes any prompt that cannot be resolved without user input to
return an error instead of blocking.`,
	SilenceErrors: true,
	SilenceUsage:  true,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// A command that must not write (server preflight) turns the
		// no-write switch on before anything below loads settings. Execute
		// already did, for the real entry point; this covers callers that
		// run rootCmd directly.
		applyNoWriteGuard(cmd)

		// Cobra checks flag groups (e.g. --tz/--utc) only after this hook
		// returns, so check them first: a later hook error, such as running
		// outside a project, must not hide a flag conflict.
		if err := cmd.ValidateFlagGroups(); err != nil {
			return err
		}
		// Likewise required flags, which cobra checks only after this hook:
		// a missing required flag is a usage error and must be reported as
		// one (with usage), before SilenceUsage is set below.
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return err
		}

		// Warn (once per process) about legacy environment variables that
		// scion no longer reads. For real top-level invocations this has
		// already run in Execute(), before any settings or project
		// resolution; this call is the deduplicated (sync.Once-guarded)
		// path for callers that invoke rootCmd directly (e.g. cmd-level
		// tests) without going through the package's own Execute().
		maybeWarnRemovedLegacyEnv(cmd)

		// Display zone for human-readable times: --tz/--utc, else the
		// process local zone. Set on every invocation so a previous
		// invocation in the same process (tests) cannot leak its zone.
		loc, err := clitime.ResolveZone(displayTZ, displayUTC)
		if err != nil {
			return err
		}
		clitime.SetZone(loc)

		if err := resolveOutputFormat(cmd); err != nil {
			return err
		}

		// Invocation is now known to be well-formed: cobra has parsed the
		// flags and validated the positional args (both happen before this
		// hook runs), and the checks above cover flag groups, required
		// flags and flag values. Anything that fails from here on — the
		// rest of this hook, PreRunE, RunE — is a runtime failure, so stop
		// Execute from printing the usage block after it (see
		// shouldShowUsageOnError). Doing it here, once, covers every
		// subcommand without each RunE having to opt in (ptone/scion#2859).
		cmd.SilenceUsage = true

		// --non-interactive implies --yes
		if nonInteractive {
			autoConfirm = true
		}

		// Enable debug mode if --debug flag is set, and in agent mode
		// ignore an inherited SCION_DEBUG (see configureDebugOutput).
		// The CLI mode depends only on the environment and global
		// settings, so it is resolved once here and reused below.
		mode := resolveMode()
		configureDebugOutput(mode, debugMode)

		// --no-hub was removed with local-only mode. The flag stays,
		// hidden, for one release so that old scripts get this guidance
		// instead of an unknown-flag error. It is checked before the
		// hub-profile gate, so every use gets the same guidance.
		if noHub {
			return errNoHubRemoved
		}

		// Windows build: a gated command refuses here, in the root pre-run
		// hook, before the command runs or does any invocation-target,
		// project or migration work of its own (cmd/platform_gate.go). The
		// CLI mode resolved above may already have read the settings.
		if err := windowsRefusal(cmd); err != nil {
			return err
		}

		// Target-hub profiles (ptone/scion#4240): refuse commands outside
		// the profile allow-list, and apply the agent-mode target rule.
		if err := checkHubProfileGate(cmd, mode); err != nil {
			return err
		}
		if hubProfileSelected() {
			// A profile names its hub: no local project, settings, registry
			// or agent-container hub checks apply, and none are read.
			if mode == ModeAgent {
				nonInteractive = true
				autoConfirm = true
			}
			cmd.SetContext(cliutil.WithRootOptions(cmd.Context(), snapshotRootOptions()))
			return nil
		}

		// Detect agent container context without a reachable Hub endpoint.
		// SCION_HOST_UID is set by the runtime when launching agent containers.
		// If present but no non-localhost Hub endpoint is configured, the CLI
		// cannot do anything useful — warn the agent and abort.
		if err := checkAgentContainerContext(cmd); err != nil {
			return err
		}

		// A config subcommand's own --global flag (config set --global,
		// config migrate --global) shadows the root --global, so cobra never
		// sets globalMode for it. Treat it as the root flag too, so the
		// command runs outside a project (ptone/scion#3317).
		if subcommandGlobalFlagSet(cmd) {
			globalMode = true
		}

		// Fill the hub endpoint and project from the current context
		// ('scion use') where no flag, environment variable or directory
		// project chose them. It runs after every --global form is known
		// and before the project requirement check, so a selected project
		// satisfies it.
		if err := resolveInvocationTarget(cmd, mode); err != nil {
			return err
		}

		if globalMode && projectPath == "" {
			projectPath = "global"
		}

		// Only check git version for commands that create worktrees (agent-related).
		// Server, config, hub, and info commands never use worktrees.
		if util.IsGitRepo() && usesWorktrees(cmd) {
			if err := util.CheckGitVersion(); err != nil {
				return fmt.Errorf("git check failed: %w", err)
			}
		}

		requiresProject := commandRequiresProject(cmd)

		// For commands that require project context, use RequireProjectPath
		// to error if no project found and --global not specified
		if requiresProject && projectPath == "" {
			if _, _, err := config.RequireProjectPath(projectPath); err != nil {
				return err
			}
		}

		// Hub-only commands never read local project settings: for them
		// --project names a hub project, not a directory.
		hubOnly := hubOnlyCommands[topLevelName(cmd)] || isAllProjectsDecisionsList(cmd)

		if !hubOnly {
			// Load settings to get cli.autohelp
			settings, err := config.LoadSettings(projectPath)
			if err == nil && settings.CLI != nil && settings.CLI.AutoHelp != nil {
				autoHelp = *settings.CLI.AutoHelp
			}

			// Check versioned settings for cli.interactive_disabled
			if vs, _, vsErr := config.LoadEffectiveSettings(projectPath); vsErr == nil && vs != nil {
				if vs.CLI != nil && vs.CLI.InteractiveDisabled != nil && *vs.CLI.InteractiveDisabled {
					nonInteractive = true
					autoConfirm = true
				}
			}
		}

		// Agent mode implies non-interactive: prompts that require stdin
		// will hang indefinitely inside an unattended agent container.
		if !nonInteractive && mode == ModeAgent {
			nonInteractive = true
			autoConfirm = true
			util.Debugf("agent mode detected, non-interactive mode auto-enabled")
		}

		// A dev token that is not sent to the selected hub: say so once
		if !hubOnly {
			printDevTokenNotSentNote(cmd.ErrOrStderr(), projectPath)
		}

		// Hand the normalized root flag values to the command (see
		// rootOptions). This must stay last so the snapshot reflects every
		// adjustment above.
		cmd.SetContext(cliutil.WithRootOptions(cmd.Context(), snapshotRootOptions()))

		return nil
	},
}

// prepareInvocation finds the command args name (a read-only tree walk:
// no flags are parsed, nothing executes) and runs the hooks that must come
// before any settings load: the no-write guard, then the legacy-env
// warning and global layout migration hook.
func prepareInvocation(args []string) *cobra.Command {
	target, _, _ := rootCmd.Find(args)
	applyNoWriteGuard(target)
	maybeWarnRemovedLegacyEnv(target)
	return target
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	// Warn about legacy environment variables scion no longer reads. This
	// must run before any settings or project resolution,
	// including the early settings load a few lines below — PersistentPreRunE
	// runs too late for that. rootCmd.Find is a read-only tree walk (no
	// flags are parsed, nothing executes), so it is safe to call before
	// ExecuteC(). Skipped for "start" under the "server"/"runtime-broker"
	// subtree, and for "server preflight"; see maybeWarnRemovedLegacyEnv.
	var cliArgs []string
	if len(os.Args) > 1 {
		cliArgs = os.Args[1:]
	}
	target := prepareInvocation(cliArgs)

	// Decide early whether an inherited SCION_DEBUG applies. This call is
	// load-bearing: the settings loads below and anything else that runs
	// before PersistentPreRunE can emit debug lines, and without it they
	// (and the SCION_DEBUG deprecation warning) would still follow the
	// inherited SCION_DEBUG inside an agent.
	// Resolving the mode loads settings, so it runs after the legacy-env
	// warning above.
	mode := resolveMode()
	configureDebugOutput(mode, false)

	// Early settings load to determine autoHelp behavior
	// This handles cases where ExecuteC fails during flag parsing or unknown commands
	tempProjectPath := ""
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if arg == "--project" || arg == "-g" {
			if i+1 < len(os.Args) {
				tempProjectPath = os.Args[i+1]
				i++
			}
		} else if strings.HasPrefix(arg, "--project=") {
			tempProjectPath = strings.TrimPrefix(arg, "--project=")
		} else if arg == "--global" {
			tempProjectPath = "global"
		}
	}
	// Hub-only commands skip it: their --project is not a directory. So do
	// hub profile invocations and "decisions list --all-projects", which
	// never read local project settings.
	if !hubOnlyCommands[topLevelName(target)] && !hubProfileRequested() && !isAllProjectsDecisionsListArgs(target, cliArgs) {
		settings, _ := config.LoadSettings(tempProjectPath)
		if settings != nil && settings.CLI != nil && settings.CLI.AutoHelp != nil {
			autoHelp = *settings.CLI.AutoHelp
		}
	}

	if mode == ModeAgent {
		// Initialize Cobra's default "help" command before applyModeRestrictions
		// so applyAgentMode can wrap it for removed command topics while keeping
		// rootCmd non-Runnable.
		rootCmd.InitDefaultHelpCmd()
	}
	applyModeRestrictions(rootCmd, mode)
	applyPlatformRestrictions(rootCmd, runtime.GOOS)
	// Shell completion of a command the Windows gate refused: no
	// completion function of the command runs (cmd/platform_gate.go).
	if completeGated(rootCmd, cliArgs, os.Stdout) {
		return
	}

	// Suppress ASCII banner in agent mode. This runs in Execute rather
	// than init(), where the mode cannot yet be resolved safely.
	if mode == ModeAgent {
		rootCmd.Long = ""
		if err := agentModeGatedInvocationError(rootCmd, cliArgs); err != nil {
			fmt.Fprint(os.Stderr, formatCLIError(os.Stderr, err))
			os.Exit(1)
		}
	}

	// "<group> <unknown> --help" is an unknown command, not the group's
	// help (ptone/scion#4579). Checked after the mode restrictions, so a
	// subcommand the mode removed reports unavailable in agent mode too.
	if err := unknownSubcommandHelpError(rootCmd, cliArgs); err != nil {
		fmt.Fprint(os.Stderr, formatCLIError(os.Stderr, err))
		os.Exit(1)
	}

	cmd, err := rootCmd.ExecuteC()
	if err != nil && topLevelName(cmd) == "ssh" {
		// scion ssh follows the ssh convention: any failure before the
		// remote command runs, from the root hook included, exits 255.
		os.Exit(reportSSHError(os.Stderr, err))
	}
	if err != nil && plainErrorCommands[topLevelName(cmd)] {
		// One plain line, no usage block, and the command's own exit code.
		os.Exit(reportPlainError(os.Stderr, err))
	}
	if err != nil {
		// A failure already reported in the JSON output only sets the exit
		// status; printing it again would add noise for JSON consumers.
		if !isReportedInJSON(err) {
			fmt.Fprint(os.Stderr, formatCLIError(os.Stderr, err))
			if showUsageForError(cmd, err, autoHelp) {
				_ = cmd.Usage()
			}
		}
		os.Exit(exitCodeFor(err))
	}
}

// plainErrorCommands are top-level commands whose failures are reported as
// one plain stderr line with no usage block, and whose exit codes follow
// the tunnel exit-code table. They run under ssh and editors, where the
// error lands in a log. One command per line.
var plainErrorCommands = map[string]bool{
	"tunnel":     true,
	"ssh-config": true,
	"vscode":     true,
}

// formatCLIError renders a failed command's error for f. The error banner is
// coloured only when f is a terminal and NO_COLOR is unset; otherwise every
// ANSI escape sequence is removed, including any carried in the error text
// itself, so piped stderr stays plain. Hub-sourced error text is routed
// through the shared CLI output sanitizer before banner formatting so control
// characters, escape sequences, and Unicode bidi/format overrides cannot
// reach the terminal even when colour is enabled.
func formatCLIError(f *os.File, err error) string {
	return util.ColorFor(f, formatCLIErrorBanner(err))
}

func formatCLIErrorBanner(err error) string {
	msg := config.RedactURLsIn(err.Error())
	if isHubSourcedError(err) {
		msg = safeMultilineText(msg)
	}
	return fmt.Sprintf("\n%s%s%sError: %s%s\n\n", util.BgRed, util.White, util.Bold, msg, util.Reset)
}

// isHubSourcedError reports whether err is, or wraps, an error carrying
// hub-sourced response text.
func isHubSourcedError(err error) bool {
	if err == nil {
		return false
	}
	var (
		apiErr          *apiclient.APIError
		wrappedHubErr   *hubError
		preflightErr    *hubclient.WorkspaceMigrationPreflightError
		pricingErr      *hubclient.PricingImportValidationError
		iapErr          *hubclient.IAPResponseError
		htmlErr         *hubclient.HTMLResponseError
		settingsErr     *hubclient.SettingsError
		launchUnreadErr *hubclient.LaunchStatusUnreadableError
		launchRejectErr *hubclient.LaunchStatusRejectedError
		launchNotRunErr *hubclient.LaunchNotRunningError
		ruleProposalErr *hubclient.RuleProposalSubmittedError
		sysOneEvalErr   *hubclient.SystemOneEvaluateAPIError
		threadGroupsErr *hubclient.ThreadGroupsNotEnabledError
	)
	return errors.As(err, &apiErr) ||
		errors.As(err, &wrappedHubErr) ||
		errors.As(err, &preflightErr) ||
		errors.As(err, &pricingErr) ||
		errors.As(err, &iapErr) ||
		errors.As(err, &htmlErr) ||
		errors.As(err, &settingsErr) ||
		errors.As(err, &launchUnreadErr) ||
		errors.As(err, &launchRejectErr) ||
		errors.As(err, &launchNotRunErr) ||
		errors.As(err, &ruleProposalErr) ||
		errors.As(err, &sysOneEvalErr) ||
		errors.As(err, &threadGroupsErr)
}

// configureDebugOutput sets up CLI debug output for one invocation. An
// explicit --debug always enables it. In agent mode the CLI also ignores
// the deprecated SCION_DEBUG alias: inside an agent it is usually inherited
// from an older broker that set it in every agent, not chosen for the
// command, and honouring it would print debug lines and the deprecation
// warning on every command. SCION_LOG_LEVEL still applies in every mode.
func configureDebugOutput(mode CLIMode, explicitDebug bool) {
	loglevel.SetIgnoreDebugAlias(mode == ModeAgent)
	if explicitDebug {
		util.EnableDebug()
	}
}

// exitCodeFor returns the process exit status for a failed command: the
// status requested by an error implementing exitCoder (anywhere in the
// wrap chain), otherwise 1.
func exitCodeFor(err error) int {
	var ec exitCoder
	if errors.As(err, &ec) && ec.ExitCode() > 0 {
		return ec.ExitCode()
	}
	return 1
}

// shouldShowUsageOnError reports whether Execute should print cmd's usage
// block after a failed invocation. cobra's own SilenceUsage handling is
// bypassed here because Execute prints the error and usage itself (for the
// colored error banner above), so this helper re-implements the same intent:
// a subcommand's SilenceUsage is set once its invocation is known to be
// well-formed, so a later runtime failure isn't mistaken for a usage error.
//
// rootCmd's PersistentPreRunE sets SilenceUsage on the executing command
// after flag parsing, positional-arg validation, flag-group/required-flag
// checks and flag-value checks have passed, so every subcommand gets this
// behaviour centrally: argument and flag errors (which fail before that
// point) show usage; errors from the rest of the hook, PreRunE or RunE do
// not. Commands may still set SilenceUsage themselves (attach does, in RunE).
//
// rootCmd itself sets SilenceUsage: true statically, but only so cobra's own
// internal auto-print never double-prints usage under the banner above — it
// is not an opt-out signal for this helper. ExecuteC returns rootCmd as cmd
// for root-level usage errors (an unknown command or an unknown global flag),
// and those must still show usage, so only a non-root command's SilenceUsage
// is honored here.
func shouldShowUsageOnError(cmd *cobra.Command, autoHelp bool) bool {
	if cmd == nil || !autoHelp {
		return false
	}
	return !cmd.HasParent() || !cmd.SilenceUsage
}

// showUsageForError decides whether Execute prints the Usage block after a
// failed invocation. This is the single statement of the usage policy
// (ptone/scion#2859):
//
//   - Argument and flag errors show usage. They are reported by cobra's own
//     flag parsing and Args validators, by the flag checks at the top of
//     root's PersistentPreRunE (flag groups, required flags, --tz, --format),
//     or, for checks that live in RunE, by returning a usageError
//     (newUsageError / asUsageError).
//   - Everything else is a runtime failure and shows no usage: root's hook
//     sets SilenceUsage on the command once the invocation is known to be
//     well-formed (see shouldShowUsageOnError), and hub failures
//     (isHubFailure) never show it.
//
// A usageError shows usage even after SilenceUsage was set, which is what
// lets a RunE flag check keep its usage block.
func showUsageForError(cmd *cobra.Command, err error, autoHelp bool) bool {
	if cmd == nil || !autoHelp {
		return false
	}
	if isUsageError(err) {
		return true
	}
	if isSilentUsageError(err) {
		return false
	}
	if isAgentModeUnavailableError(err) {
		return false
	}
	if isHubFailure(err) {
		return false
	}
	return shouldShowUsageOnError(cmd, autoHelp)
}

// usageError marks an argument or flag validation error returned from RunE
// (or a helper it calls), after root's hook has set SilenceUsage. Error() is
// the wrapped error's message unchanged, and Unwrap exposes it, so
// errors.Is/As and the exit code behave as for the unwrapped error.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// newUsageError is fmt.Errorf for argument/flag validation errors in RunE:
// the result shows the Usage block (see showUsageForError).
func newUsageError(format string, a ...any) error {
	return &usageError{err: fmt.Errorf(format, a...)}
}

// asUsageError marks an existing validation error (e.g. from a shared flag
// parser) as a usage error. It returns nil for a nil err.
func asUsageError(err error) error {
	if err == nil {
		return nil
	}
	return &usageError{err: err}
}

// isUsageError reports whether err, or anything it wraps, is a usageError.
func isUsageError(err error) bool {
	var ue *usageError
	return errors.As(err, &ue)
}

// silentUsageError marks an argument or flag hint error (such as a misplaced
// flag like `scion message --to`) that already provides targeted guidance and
// should not dump the command's full usage block.
type silentUsageError struct{ err error }

func (e *silentUsageError) Error() string { return e.err.Error() }
func (e *silentUsageError) Unwrap() error { return e.err }

func newSilentUsageError(format string, a ...any) error {
	return &silentUsageError{err: fmt.Errorf(format, a...)}
}

func isSilentUsageError(err error) bool {
	var se *silentUsageError
	return errors.As(err, &se)
}

func commandInSubtree(cmd *cobra.Command, name string) bool {
	for current := cmd; current != nil; current = current.Parent() {
		if current.Name() == name {
			return true
		}
	}
	return false
}

func init() {
	rootCmd.Long = util.ColorFor(os.Stdout, util.GetBanner()) + "\n" + rootCmd.Long
	rootCmd.PersistentFlags().StringVarP(&projectPath, "project", "g", "", "Project identifier: path, slug (with Hub), or git URL (with Hub)")

	rootCmd.PersistentFlags().BoolVar(&globalMode, "global", false, "Use the global project (equivalent to --project global)")
	rootCmd.PersistentFlags().StringVarP(&profile, "profile", "p", "", "Configuration profile to use (for legacy profile-based Runtime Brokers; select flat Runtime Brokers with --broker)")
	rootCmd.PersistentFlags().StringVar(&outputFormat, "format", "", "Output format (e.g., json)")
	rootCmd.PersistentFlags().BoolVar(&outputJSONFlag, "json", false, "Output in JSON format (alias for --format json)")

	// Hub integration flags
	rootCmd.PersistentFlags().StringVar(&hubEndpoint, "hub", "", "Hub nickname or API endpoint URL (overrides SCION_HUB_ENDPOINT)")
	_ = rootCmd.RegisterFlagCompletionFunc("hub", completeHubNames)
	rootCmd.PersistentFlags().BoolVar(&noHub, "no-hub", false, "Removed: local-only mode no longer exists; scion always uses a hub")
	_ = rootCmd.PersistentFlags().MarkHidden("no-hub")

	// Confirmation and non-interactive flags
	rootCmd.PersistentFlags().BoolVarP(&autoConfirm, "yes", "y", false, "Answer Yes to every confirmation prompt, including destructive ones (required to confirm when stdin is not a terminal)")
	rootCmd.PersistentFlags().BoolVar(&nonInteractive, "non-interactive", false, "Non-interactive mode: implies --yes (answers Yes to every confirmation), errors on ambiguous prompts")

	// Display zone for human-readable times (JSON output is always UTC)
	rootCmd.PersistentFlags().StringVar(&displayTZ, "tz", "", "Show times in this IANA time zone, e.g. America/New_York (default: local zone; JSON output is unchanged)")
	rootCmd.PersistentFlags().BoolVar(&displayUTC, "utc", false, "Show times in UTC (JSON output is unchanged)")
	rootCmd.MarkFlagsMutuallyExclusive("tz", "utc")

	// Debug mode flag
	rootCmd.PersistentFlags().BoolVar(&debugMode, "debug", false, "Enable debug output from this command only; agents it starts are not affected (use --agent-log-level on start or resume for that). 'scion server start' has its own --debug (see its help).")

	// Hide flags leaked from rclone via transitive import.
	// These are registered on pflag.CommandLine (the global flag set), which
	// cobra merges into the root command's flags automatically.
	for _, name := range []string{"cpuprofile", "memprofile", "stats"} {
		if f := pflag.CommandLine.Lookup(name); f != nil {
			f.Hidden = true
		}
	}

	// Add help topic command for global flags.
	// FlagUsages() is evaluated lazily in Run/help so that flags registered
	// by other files' init() functions are always included regardless of
	// file-name-driven init order.
	globalFlagsCmd := &cobra.Command{
		Use:   "global-flags",
		Short: "Global flags available to all commands",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("Global flags available to all scion commands:")
			fmt.Println()
			fmt.Print(rootCmd.PersistentFlags().FlagUsages())
		},
	}
	globalFlagsCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		fmt.Println("Global flags available to all scion commands:")
		fmt.Println()
		fmt.Print(rootCmd.PersistentFlags().FlagUsages())
	})
	rootCmd.AddCommand(globalFlagsCmd)

	// Custom usage template: on subcommands, replace the full Global Flags
	// block with a one-liner reference to "scion help global-flags".
	rootCmd.SetUsageTemplate(`Usage:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

Aliases:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

Examples:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

Available Commands:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

Additional Commands:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Use "scion help global-flags" for global flag details.{{end}}{{if .HasHelpSubCommands}}

Additional help topics:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Use "{{.CommandPath}} [command] --help" for more information about a command.{{end}}
`)
}

// errNoHubRemoved is returned for any use of the removed --no-hub flag.
var errNoHubRemoved = fmt.Errorf("--no-hub was removed together with local-only mode; scion always uses a hub. See %s", hubsync.LocalModeRemovalDocsURL)

// IsAutoConfirm returns true if prompts should be auto-confirmed.
func IsAutoConfirm() bool {
	return autoConfirm
}

// IsNonInteractive returns true if the CLI is running in full non-interactive mode.
// This implies autoConfirm but additionally causes ambiguous prompts (those without
// a deterministic default) to return errors instead of blocking on stdin.
func IsNonInteractive() bool {
	return nonInteractive
}

// printDevTokenNotSentNote prints one note on stderr when a dev token set
// explicitly (SCION_DEV_TOKEN or SCION_DEV_TOKEN_FILE) would be the CLI's
// credential for the selected hub, but the hub is not a loopback hub, so the
// token is not sent (isLocalhostEndpoint). It explains why such a hub then
// sees an unauthenticated request. Nothing is printed for a loopback hub,
// without a selected hub, when another credential (a login, an agent token,
// SCION_HUB_TOKEN) applies, or when the token comes only from the
// ~/.scion/dev-token file, which the local workstation server writes and a
// user of a remote hub does not mean to send.
func printDevTokenNotSentNote(stderr io.Writer, projectPath string) {
	endpoint := invocationHubEndpoint()
	if endpoint == "" || isLocalhostEndpoint(endpoint) {
		return
	}
	settings, err := config.LoadSettings(projectPath)
	if err != nil {
		return
	}
	if getAuthInfo(settings, endpoint).MethodType != "devauth" {
		return
	}
	if _, source := apiclient.ResolveDevTokenWithSource(); source == apiclient.DevTokenSourceDefaultFile {
		return
	}
	_, _ = fmt.Fprintf(stderr, "Note: the dev token is used only for a local hub; it is not sent to %s.\n", config.RedactURL(endpoint))
}

// checkAgentContainerContext detects when the CLI is running inside an agent
// container (SCION_HOST_UID is set) but has no reachable Hub endpoint. In that
// scenario the CLI cannot manage agents, projects, or any other resources, so we
// print a prominent banner and return an error to prevent confusion.
// A small set of informational commands (version, help, completion, doctor,
// config) are exempted so the agent can still inspect its environment.
func checkAgentContainerContext(cmd *cobra.Command) error {
	if os.Getenv("SCION_HOST_UID") == "" {
		// Not inside an agent container — nothing to check.
		return nil
	}

	cmdName := cmd.Name()
	switch cmdName {
	case "help", "version", "completion", "doctor", "config", "whoami", "scion", "global-flags":
		return nil
	}
	if cmd.Parent() != nil && cmd.Parent().Name() == "config" {
		return nil
	}
	// design Amendment A26.2 O1: `scion reincarnate --handoff-template` is a
	// pure local print (no Hub, no env, no target resolution — see its RunE),
	// so it must work regardless of container/Hub context, exactly like the
	// informational commands above.
	if isReincarnateHandoffTemplateInvocation(cmd) {
		return nil
	}

	// Resolve the hub endpoint from flags and env vars (settings may not
	// load cleanly inside a container, so check env vars directly too).
	endpoint := hubEndpoint
	if endpoint == "" {
		endpoint = os.Getenv("SCION_HUB_ENDPOINT")
	}
	if endpoint == "" {
		endpoint = os.Getenv("SCION_HUB_URL")
	}

	if endpoint != "" && !isLocalEndpoint(endpoint) {
		// A reachable (non-localhost) Hub endpoint is configured — all good.
		return nil
	}

	// With --network=host, the container shares the host's network namespace,
	// so localhost endpoints are reachable.
	if endpoint != "" && os.Getenv("SCION_NETWORK_MODE") == "host" {
		return nil
	}

	reason := "no Hub endpoint is configured"
	if endpoint != "" {
		reason = fmt.Sprintf("the Hub endpoint (%s) points to localhost, which is not reachable from inside this container", config.RedactURL(endpoint))
	}

	return fmt.Errorf(
		"%s%s╔══════════════════════════════════════════════════════════════════╗%s\n"+
			"%s%s║  SCION CLI — Running inside an agent container                 ║%s\n"+
			"%s%s╠══════════════════════════════════════════════════════════════════╣%s\n"+
			"%s%s║                                                                  ║%s\n"+
			"%s%s║  The scion CLI cannot be used from within an agent container     ║%s\n"+
			"%s%s║  because %s.%s\n"+
			"%s%s║                                                                  ║%s\n"+
			"%s%s║  To use the CLI, configure a reachable Hub endpoint:             ║%s\n"+
			"%s%s║    • Set SCION_HUB_ENDPOINT to a non-localhost URL               ║%s\n"+
			"%s%s║    • Or pass --hub <url> on the command line                     ║%s\n"+
			"%s%s║                                                                  ║%s\n"+
			"%s%s║  Allowed commands: version, help, doctor, config                 ║%s\n"+
			"%s%s╚══════════════════════════════════════════════════════════════════╝%s",
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, reason, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
		util.Bold, util.Yellow, util.Reset,
	)
}

// usesWorktrees returns true if the given command (or its parent) creates git
// worktrees — i.e. agent launch commands. Server, config, hub, and info
// commands never create worktrees and should not be blocked by a git version check.
func usesWorktrees(cmd *cobra.Command) bool {
	if cmd.Name() == "start" || cmd.Name() == "run" {
		for c := cmd; c != nil; c = c.Parent() {
			if c.Name() == "server" {
				return false
			}
		}
		return true
	}
	return false
}

// isLocalEndpoint returns true if the given endpoint URL points to a local address
// (localhost, 127.0.0.1, ::1, or 0.0.0.0).
func isLocalEndpoint(endpoint string) bool {
	if endpoint == "" {
		return false
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0"
}
