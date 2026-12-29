package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

type CLIMode string

const (
	ModeHuman CLIMode = "human"
	ModeAgent CLIMode = "agent"
)

// removedModeAssistant is the value of a CLI mode that has been removed.
// A SCION_CLI_MODE or cli.mode value that still names it is ignored with
// a single warning, and the CLI runs in human mode.
const removedModeAssistant = "assistant"

// removedModeWarnOnce makes sure the removed-mode warning is printed at
// most once per process, even though resolveMode is called many times.
var removedModeWarnOnce = &sync.Once{}

func warnRemovedMode(source string) {
	removedModeWarnOnce.Do(func() {
		fmt.Fprintf(os.Stderr, "Warning: %s=%q: the %q CLI mode has been removed and is ignored; running in %q mode\n",
			source, removedModeAssistant, removedModeAssistant, ModeHuman)
	})
}

// agentAllowed lists commands available in agent mode.
// Uses dot-separated command paths: "notifications.ack", "schedule.list", etc.
// Every entry — including parent commands — must be listed explicitly;
// parents are NOT implicitly allowed when a child is listed.
//
// Deliberately absent: "runtime-broker.convert" in every mode (--plan,
// --apply, --status, --rollback, --wake). It is human mode only: it acts on this
// host's Runtime Broker identity, settings and Hub rows, which an agent in
// a container must not change. cmd/platform_gate.go keeps it off Windows.
//
// Deliberately absent: "runtime-broker.sa-mappings" (list, set, unset, clear)
// (ptone/scion#12041). Human-mode only: agents in containers must never alter
// broker Workload Identity ServiceAccount mappings; the Hub PATCH endpoint also
// enforces session-only credentials. cmd/platform_gate.go keeps it off Windows.
//
// Deliberately absent: "admin", "admin.promote", "admin.settings.reset",
// "admin.system-one.instance.*" (create, list, delete, probe),
// "admin.pricing.*" (export, import), and "admin.attachments.*" (backfill).
// Hub administration (break-glass DB recovery, System One provider instances,
// pricing configuration, attachment backfill) is human-mode only.
//
// Deliberately absent: "project.system-one.*" (list, add, remove, set).
// Per-project System One instance allowlists (ptone/scion#8045 D1) control
// external model egress and are managed by project owners/admins and Hub
// admins only; agents must not be able to modify the allowlist.
//
// Deliberately absent: "exec-container" (show, set, clear). Human-mode only
// per ptone/scion#8812 decision D4 (the Hub endpoint is session-only too);
// cmd/platform_gate.go keeps it off Windows in v1.
//
// Deliberately absent: "inbox". Human-mode only (ptone/scion#9008, parent
// ptone/scion#8962): GET /api/v1/users/me/inbox/summary refuses agent
// identities, and agents already have scion decisions and scion notifications.
//
// Deliberately absent: "message.get". Human-mode only (ptone/scion#3672):
// GET /api/v1/messages/{id} requires a user identity and refuses agent tokens
// (agents read messages via scion conversation get-message).
//
// Deliberately absent: "login". Human-mode only (ptone/scion#9744): top-level
// alias for 'scion hub auth login', which performs interactive user OAuth.
//
// Deliberately absent: "project.export" and "project.import" (ptone/scion#1174,
// decision OQ-10). Human-mode only: export carries non-sensitive env values and
// hook scripts; import creates projects and accepts executable content.
//
// Deliberately absent: "agent" and "agent.acknowledge-mounts"
// (ptone/scion#7171). Human/admin-only: acknowledging an unverified bind-mount
// hold must never be callable by an agent token; Hub also enforces session-only
// admin authorization.
//
// Deliberately absent: "project.migrate-workspace" (ptone/scion#10857).
// Human-mode only: operator-managed workspace migration that changes sibling
// agents' workspace layout; the Hub route also refuses agent identities.
//
// Deliberately absent: "config" and all subcommands, including "config.hub.*"
// (maintenance get/set/on/off, skills list/add/remove/set; ptone/scion#7371).
// Hub-level configuration documents are human-mode only on all platforms.
//
// Deliberately absent: "live" (ptone/scion#12198). Human-mode only: interactive
// Voice Mode push-to-talk terminal client connecting to the user's personal
// Hub voice session; agents inside containers must never invoke it.
//
// Deliberately absent: "update" (ptone/scion#12743). Human-mode only: container
// images are broker/image-managed; agents inside containers must never replace
// the scion binary. cmd/platform_gate.go allows it on Windows.
//
// Deliberately absent: "hub.profile.identities" (list, link, set-primary,
// unlink) and "hub.users.identities", "hub.users.merge", "hub.users.merges"
// (ptone/scion#12661). Human-mode only: agents in containers must never
// inspect, link, unlink, or merge human authentication identities.
// cmd/platform_gate.go allows them on Windows.
var agentAllowed = map[string]bool{
	"create":                      true,
	"delete":                      true,
	"expose":                      true, // acts only as the calling agent (ptone/scion#4728)
	"keys":                        true,
	"label":                       true, // direct children only, non-reserved keys; Hub enforces (ptone/scion#9867)
	"list":                        true,
	"logs":                        true,
	"look":                        true,
	"message":                     true,
	"message.status":              true,
	"reincarnate":                 true,
	"resume":                      true,
	"show":                        true, // read-only single-agent inspection (ptone/scion#8244)
	"start":                       true,
	"stop":                        true,
	"suspend":                     true,
	"unexpose":                    true, // acts only as the calling agent (ptone/scion#4728)
	"usage":                       true, // own project or own agent usage; Hub enforces scope (ptone/scion#9239)
	"usage.budgets":               true, // own project token budgets; Hub enforces scope (ptone/scion#9240); usage.budgets.override is deliberately absent (human/admin only)
	"version":                     true,
	"whoami":                      true,
	"global-flags":                true,
	"notifications":               true,
	"notifications.ack":           true,
	"notifications.subscribe":     true,
	"notifications.unsubscribe":   true,
	"notifications.update":        true,
	"notifications.subscriptions": true,
	"schedule":                    true,
	"schedule.list":               true,
	"schedule.get":                true,
	"schedule.events":             true,
	"schedule.events.output":      true,
	"schedule.cancel":             true,
	"schedule.create":             true,
	"schedule.create-recurring":   true,
	"schedule.pause":              true,
	"schedule.resume":             true,
	"schedule.run":                true,
	"schedule.delete":             true,
	"schedule.history":            true,
	"shared-dir":                  true,
	"shared-dir.list":             true,
	"shared-dir.info":             true,
	"templates":                   true,
	"templates.list":              true,
	"templates.show":              true,
	"templates.create":            true,
	"templates.clone":             true,
	"templates.delete":            true,
	"templates.update-default":    true,
	"templates.import":            true,
	"templates.import-url":        true,
	"templates.update":            true,
	"templates.sync":              true,
	"templates.push":              true,
	"templates.pull":              true,
	"templates.status":            true,
	"template":                    true,
	"template.list":               true,
	"template.show":               true,
	"template.clone":              true,
	"template.delete":             true,
	"template.import":             true,
	"template.import-url":         true,
	"template.update":             true,
	"template.sync":               true,
	"template.push":               true,
	"template.pull":               true,
	"template.status":             true,
	"harness-config":              true,
	"harness-config.list":         true,
	"harness-config.show":         true,
	"harness-config.install":      true,
	"harness-config.sync":         true,
	"harness-config.push":         true,
	"harness-config.pull":         true,
	"harness-config.delete":       true,
	"harness-config.reset":        true,
	"harness-config.upgrade":      true,
	"user":                        true,
	"user.skills":                 true,
	"user.skills.list":            true,
	"user.skills.add":             true,
	"user.skills.remove":          true,
	"skills":                      true,
	"skills.list":                 true,
	"skills.show":                 true, // text output also lists versions (skills.versions itself is not allowed)
	"skills.publish":              true, // own-project skill publish only; hub enforces project:skill:write (ptone/scion#8734)
	"skill":                       true,
	"skill.list":                  true,
	"project":                     true,
	"project.skills":              true,
	"project.skills.list":         true,
	"project.skills.add":          true,
	"project.skills.remove":       true,
	// Read-only status of one service account; the mutating subcommands
	// (add, mint, verify, remove) and list stay out (ptone, ptone/scion#4018).
	"project.service-accounts":      true,
	"project.service-accounts.show": true,
	// Read-only GitHub App status for the project (ptone/scion#9327, #9336).
	// project.github.bind, unbind, permissions.set/reset, and repos.add/remove
	// are deliberately absent: mutating GitHub integration settings is a
	// human/admin operation.
	"project.github":             true,
	"project.github.status":      true,
	"project.github.permissions": true,
	"project.github.repos":       true,
	"project.github.repos.list":  true,
	// project.git-key.generate, set, remove, and pin-host are deliberately absent:
	// project SSH key and known_hosts mutations require a human project admin
	// (ptone/scion#1421, D8). Only read-only public metadata (show) is agent-allowed.
	"project.git-key":      true,
	"project.git-key.show": true,
	// Offline, read-only local bundle structural validation (ptone/scion#1174, OQ-10):
	// no Hub calls and no persistent state changes. project.export and project.import
	// remain human-only.
	"project.bundle":          true,
	"project.bundle.validate": true,
	// Read-only Jira Cloud status for the project (ptone/scion#10054, Q7).
	// project.jira.bind, unbind, and verify are deliberately absent: mutating
	// Jira bindings/verification is a human/admin session-only operation.
	"project.jira":               true,
	"project.jira.status":        true,
	"set-message-mode":           true,
	"conversation":               true,
	"conversation.list":          true,
	"conversation.messages":      true,
	"conversation.get":           true,
	"conversation.get-message":   true,
	"conversation.link":          true,
	"conversation.create":        true,
	"conversation.set-default":   true,
	"conversation.participants":  true,
	"conversation.join":          true,
	"conversation.leave":         true,
	"conversation.archive":       true,
	"conversation.unarchive":     true,
	"conversation.catch-up":      true,
	"conversation.react":         true,
	"conversation.reactions":     true,
	"artifact":                   true,
	"artifact.publish":           true,
	"artifact.get":               true,
	"artifact.versions":          true,
	"artifact.list":              true,
	"artifact.view":              true,
	"artifact.comments":          true,
	"artifact.request-review":    true,
	"artifact.review-requests":   true,
	"artifact.drafts":            true,
	"artifact.drafts.list":       true,
	"artifact.drafts.pull":       true,
	"artifact.drafts.rm":         true,
	"artifact.app":               true,
	"artifact.app.get":           true,
	"artifact.app.respond":       true,
	"artifact.app.handler":       true,
	"artifact.app.handler.set":   true,
	"artifact.app.handler.list":  true,
	"artifact.app.handler.clear": true,
	"artifact.app.handler.test":  true,
	"artifact.app.state":         true,
	"artifact.app.state.get":     true,
	"artifact.app.state.set":     true,
	"artifact.build-pack":        true,
	"artifact.build-pack.list":   true,
	"artifact.build-pack.get":    true,
	"artifact.transfer":          true, // owning agent to own direct child only; Hub enforces (ptone/scion#12576)
	// artifact share, artifact grants and artifact delete are human-only and
	// deliberately absent (ptone/scion#4529, ptone/scion#4579): agents may not
	// share or delete artifacts, or manage their grants.
	// artifact dismiss-review is human-only: agents are never requested reviewers
	// (ptone/scion#9296).
	// Target-hub profiles and test identities (ptone/scion#4240).
	// These run in agent mode only against a target-hub profile whose
	// endpoint is not the agent's own hub; the run-time refusal is in
	// checkHubProfileGate and the profile commands (hub_profile.go).
	// Every other hub child stays removed, and hub.test-identity.delegate
	// (the human consent step) is human only.
	"hub":                        true,
	"hub.status":                 true,
	"hub.profile":                true,
	"hub.profile.add":            true,
	"hub.profile.list":           true,
	"hub.profile.show":           true,
	"hub.profile.remove":         true,
	"hub.test-identity":          true,
	"hub.test-identity.issue":    true,
	"hub.test-identity.token":    true,
	"hub.test-identity.list":     true,
	"hub.test-identity.delete":   true,
	"hub.test-identity.teardown": true,
	"hub.test-identity.web-code": true,
	// Issuer cleanup and provenance (Phase 3c, DEC-7): the same gate, so
	// an agent runner can verify a run by absence on a target hub.
	"hub.test-identity.cleanup":    true,
	"hub.test-identity.provenance": true,
	// issue-admin (X4b, DEC-7) issues through the profile's admin
	// delegation; it needs a profile in every mode.
	"hub.test-identity.issue-admin": true,

	// Project thread groups (ptone/scion#4424, design section 4 and
	// decision Q3): agents may list, read, create, rename and re-file
	// threads. conversation.group.delete is deliberately absent: only
	// users may delete a thread group, and the hub refuses an agent.
	"conversation.group":        true,
	"conversation.group.list":   true,
	"conversation.group.get":    true,
	"conversation.group.create": true,
	"conversation.group.rename": true,
	"conversation.group.add":    true,
	"conversation.group.remove": true,

	// Secret reads, writes, and agent self-service secret requests as the
	// calling agent (ptone/scion#5013, ptone/scion#8747, ptone/scion#9297).
	// Hub routes enforce AgentIdentity and hub.agent_secrets on --scope agent
	// and secret.request.*.
	"secret":                  true,
	"secret.get":              true,
	"secret.list":             true,
	"secret.set":              true,
	"secret.request":          true,
	"secret.request.list":     true,
	"secret.request.withdraw": true,

	// Command-request self-service list for agents (ptone/scion#9278 §4.5).
	// command.request.approve and command.request.dismiss are human-only and intentionally omitted.
	"command":                  true,
	"command.request":          true,
	"command.request.list":     true,
	"command.request.withdraw": true,

	// Decision self-service as the calling agent (ptone/scion#7797,
	// decision Q1; withdraw ptone/scion#8190). Hub routes enforce
	// AgentIdentity and web.decisions.
	"decisions":          true,
	"decisions.list":     true,
	"decisions.show":     true,
	"decisions.record":   true,
	"decisions.withdraw": true,

	// Event triggers and webhook endpoints (ptone/scion#8028, Stage 1 §12):
	// Hub routes enforce hub.triggers and caller-scoped ownership for agents.
	"trigger":          true,
	"trigger.create":   true,
	"trigger.get":      true,
	"trigger.list":     true,
	"trigger.delete":   true,
	"trigger.pause":    true,
	"trigger.resume":   true,
	"trigger.render":   true,
	"trigger.simulate": true,
	"trigger.validate": true,
	"trigger.history":  true,
	// trigger.update is deliberately absent: agent callers cannot PATCH
	// trigger definitions (agentTriggerEditAllowed = false).
	"trigger.event":                 true,
	"trigger.event.list":            true,
	"trigger.event.get":             true,
	"trigger.webhook":               true,
	"trigger.webhook.create":        true,
	"trigger.webhook.get":           true,
	"trigger.webhook.list":          true,
	"trigger.webhook.update":        true,
	"trigger.webhook.disable":       true,
	"trigger.webhook.enable":        true,
	"trigger.webhook.rotate-secret": true,
	"trigger.webhook.test-send":     true,
	"trigger.webhook.delete":        true,
	"trigger.preset":                true,
	"trigger.preset.list":           true,
	"trigger.preset.show":           true,
	"trigger.preset.apply":          true,
	// Chat trigger source management (ptone/scion#12066 Rev 4, decisions
	// p3-chat-cli-modes-12066 / p3-chat-cli-windows-12066):
	// trigger.chat and trigger.chat.status are agent-allowed (read-only);
	// trigger.chat.enable and trigger.chat.disable are human-only (API refuses agents 403).
	"trigger.chat":        true,
	"trigger.chat.status": true,
	// Read-only GitHub trigger source status for the project (ptone/scion#11898,
	// ptone decision trigger_github_status_v2 = get_only_redacted). The Hub
	// redacts cross-project routing details for agent identities.
	// trigger.github.settings and trigger.github.primary (list/set/unset) are
	// deliberately absent: mutating GitHub trigger settings or primary repo
	// routing is a human/admin operation (API refuses agents 403).
	"trigger.github":        true,
	"trigger.github.status": true,
	// trigger.jira (status, settings) are deliberately absent (ptone/scion#10055,
	// Jira architecture §3.8): human-mode only; the project Jira trigger settings
	// route denies agent identities.

	// Project message policy read-only inspection and dry-run testing
	// (ptone/scion#8047, ptone/scion#12076): agents may inspect active project
	// policies with list and get and dry-run evaluate with test (stores
	// nothing). Authoring, deletion, and decision log queries (create, update,
	// delete, decisions) are deliberately absent and remain human-mode only.
	"message-policy":         true,
	"message-policy.list":    true,
	"message-policy.get":     true,
	"message-policy.test":    true,
	"message-policy.presets": true,

	// Standalone System One evaluation (ptone/scion#10138, ptone/scion#10139, D7(a)):
	// Hub enforces hub.system_one_evaluate, project opt-in, and project isolation.
	"system-one":           true,
	"system-one.evaluate":  true,
	"system-one.instances": true,

	// Rule authoring proposals (ptone/scion#10467; agent/Windows availability
	// confirmed by ptone, decision rule_proposals_cli_modes):
	// Agents may list, show, and withdraw their own proposals (Hub enforces
	// hub.rule_proposals and caller-scoped ownership). rule.proposals.approve
	// and rule.proposals.reject are human-only and deliberately absent.
	"rule":                    true,
	"rule.proposals":          true,
	"rule.proposals.list":     true,
	"rule.proposals.show":     true,
	"rule.proposals.withdraw": true,
}

// resolveMode determines the active CLI mode from environment and settings.
// Priority: SCION_CLI_MODE env var > cli.mode setting > default (human).
func resolveMode() CLIMode {
	if envMode := os.Getenv("SCION_CLI_MODE"); envMode != "" {
		switch CLIMode(envMode) {
		case ModeHuman, ModeAgent:
			return CLIMode(envMode)
		case removedModeAssistant:
			warnRemovedMode("SCION_CLI_MODE")
			return ModeHuman
		default:
			fmt.Fprintf(os.Stderr, "Warning: unrecognized SCION_CLI_MODE=%q, defaulting to %q\n", envMode, ModeHuman)
			return ModeHuman
		}
	}

	// With a hub profile selected, read only the global settings: a
	// profile command never reads local project settings.
	settingsPath := ""
	if hubProfileRequested() {
		settingsPath = "global"
	}
	settings, err := config.LoadSettings(settingsPath)
	if err == nil && settings != nil && settings.CLI != nil && settings.CLI.Mode != "" {
		switch CLIMode(settings.CLI.Mode) {
		case ModeHuman, ModeAgent:
			return CLIMode(settings.CLI.Mode)
		case removedModeAssistant:
			warnRemovedMode("cli.mode")
			return ModeHuman
		default:
			fmt.Fprintf(os.Stderr, "Warning: unrecognized cli.mode=%q in settings, defaulting to %q\n", settings.CLI.Mode, ModeHuman)
			return ModeHuman
		}
	}

	return ModeHuman
}

// applyModeRestrictions removes commands from the Cobra tree that are not
// permitted in mode (normally the result of resolveMode).
func applyModeRestrictions(root *cobra.Command, mode CLIMode) {
	if mode == ModeAgent {
		applyAgentMode(root)
	}
	hideOtherModeFlags(root, mode)
}

// cliModeFlagAnnotation marks a flag that only one CLI mode accepts. Its
// value is the mode (ModeHuman or ModeAgent). In the other mode the flag is
// hidden from help (applyModeRestrictions) and refused when set
// (checkFlagsForMode).
const cliModeFlagAnnotation = "scion_cli_mode"

// markFlagsForMode marks cmd's local flags names as accepted only in mode.
//
// Hiding is automatic (applyModeRestrictions), but refusing is opt-in: a
// command that marks flags must call checkFlagsForMode(cmd, resolveMode())
// at the top of its RunE, before acting on any flag (as runDecisionsList
// does). Without that call a marked flag set in the other mode is hidden
// from help yet still accepted.
func markFlagsForMode(cmd *cobra.Command, mode CLIMode, names ...string) {
	for _, name := range names {
		if err := cmd.Flags().SetAnnotation(name, cliModeFlagAnnotation, []string{string(mode)}); err != nil {
			panic(fmt.Sprintf("markFlagsForMode: %s: %v", cmd.CommandPath(), err))
		}
	}
}

// flagModeOf returns the only mode that accepts f, or "" for every mode.
func flagModeOf(f *pflag.Flag) CLIMode {
	if v := f.Annotations[cliModeFlagAnnotation]; len(v) == 1 {
		return CLIMode(v[0])
	}
	return ""
}

// hideOtherModeFlags hides, in every command under root, the flags marked
// for a mode other than mode.
func hideOtherModeFlags(root *cobra.Command, mode CLIMode) {
	root.Flags().VisitAll(func(f *pflag.Flag) {
		if m := flagModeOf(f); m != "" && m != mode {
			f.Hidden = true
		}
	})
	for _, child := range root.Commands() {
		hideOtherModeFlags(child, mode)
	}
}

// checkFlagsForMode returns a usage error naming the first flag set on cmd
// that mode does not accept.
func checkFlagsForMode(cmd *cobra.Command, mode CLIMode) error {
	var err error
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if err != nil || !f.Changed {
			return
		}
		if m := flagModeOf(f); m != "" && m != mode {
			err = newUsageError("--%s is available only in %s mode; this CLI is in %s mode", f.Name, m, mode)
		}
	})
	return err
}

// agentRemovedSubcommandsAnnotation stores the direct subcommands removed from
// a command in agent mode as newline-separated "name=canonical" entries (so
// aliases map back to their canonical command name).
const agentRemovedSubcommandsAnnotation = "scion_agent_removed_subcommands"

type agentModeUnavailableError struct {
	command string // full command path, e.g. "scion server"
}

func (e *agentModeUnavailableError) Error() string {
	return fmt.Sprintf("command %q is not available in agent mode", e.command)
}

func isAgentModeUnavailableError(err error) bool {
	var e *agentModeUnavailableError
	return errors.As(err, &e)
}

func setRemovedSubcommands(cmd *cobra.Command, removed map[string]string) {
	if len(removed) == 0 {
		return
	}
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	parts := make([]string, 0, len(removed))
	for k, v := range removed {
		parts = append(parts, k+"="+v)
	}
	cmd.Annotations[agentRemovedSubcommandsAnnotation] = strings.Join(parts, "\n")
}

func lookupRemovedSubcommand(cmd *cobra.Command, name string) (string, bool) {
	raw := cmd.Annotations[agentRemovedSubcommandsAnnotation]
	if raw == "" {
		return "", false
	}
	prefix := name + "="
	for _, entry := range strings.Split(raw, "\n") {
		if canonical, ok := strings.CutPrefix(entry, prefix); ok {
			return canonical, true
		}
	}
	return "", false
}

// agentModeGatedInvocationError checks whether args invoke a top-level command
// that applyAgentMode removed from root. Keeping root non-Runnable preserves
// Cobra's root usage block (no "scion [flags]") and "Unknown help topic"
// behavior; Execute calls this check before ExecuteC so gated top-level
// commands (and their --help forms) still report "not available in agent mode".
func agentModeGatedInvocationError(root *cobra.Command, args []string) error {
	positional := positionalArgs(root, args)
	if len(positional) == 0 {
		return nil
	}
	if canonical, ok := lookupRemovedSubcommand(root, positional[0]); ok {
		return &agentModeUnavailableError{command: root.CommandPath() + " " + canonical}
	}
	return nil
}

// agentModeRemovedCommand walks command path tokens from root and returns an
// agentModeUnavailableError if any segment names a command removed in agent
// mode (including aliases). Used by the wrapped "help" command.
func agentModeRemovedCommand(root *cobra.Command, args []string) error {
	cur := root
	for _, arg := range args {
		if canonical, ok := lookupRemovedSubcommand(cur, arg); ok {
			return &agentModeUnavailableError{command: cur.CommandPath() + " " + canonical}
		}
		var next *cobra.Command
		for _, child := range cur.Commands() {
			if child.Name() == arg || child.HasAlias(arg) {
				next = child
				break
			}
		}
		if next == nil {
			return nil
		}
		cur = next
	}
	return nil
}

func applyAgentMode(root *cobra.Command) {
	// Prevent Cobra's ExecuteC from lazily re-adding the built-in "completion"
	// command after removeCommands strips it in agent mode.
	root.CompletionOptions.DisableDefaultCmd = true
	removed := removeCommands(root, "", func(path string) bool {
		return !agentAllowed[path]
	})
	// Record Cobra's built-in "completion" command even when it has not been
	// lazily added to root yet, so "scion completion" and "scion help completion"
	// report unavailable rather than unknown.
	if removed == nil {
		removed = map[string]string{}
	}
	removed["completion"] = "completion"
	setRemovedSubcommands(root, removed)
	wrapHelpCommandForAgentMode(root)
}

// wrapHelpCommandForAgentMode wraps root's "help" subcommand (when present) so
// "scion help <gated>" reports agentModeUnavailableError while "scion help
// <allowed>" and "scion help <unknown>" keep Cobra's standard help behavior.
func wrapHelpCommandForAgentMode(root *cobra.Command) {
	var helpCmd *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "help" {
			helpCmd = c
			break
		}
	}
	if helpCmd == nil {
		return
	}
	origRun := helpCmd.Run
	origRunE := helpCmd.RunE
	helpCmd.Run = nil
	helpCmd.RunE = func(c *cobra.Command, args []string) error {
		if err := agentModeRemovedCommand(c.Root(), args); err != nil {
			return err
		}
		if origRunE != nil {
			return origRunE(c, args)
		}
		if origRun != nil {
			origRun(c, args)
		}
		return nil
	}
}

// removeCommands walks the command tree and removes commands where shouldRemove
// returns true, returning a map from each removed direct child's name (and
// aliases) to its canonical name. It is currently called only by applyAgentMode,
// so removed children are recorded as unavailable in agent mode on their
// surviving parent.
func removeCommands(parent *cobra.Command, prefix string, shouldRemove func(string) bool) map[string]string {
	var removed map[string]string
	for _, child := range parent.Commands() {
		name := child.Name()
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}

		if name == "help" {
			continue
		}

		hadSubcommands := child.HasSubCommands()
		var childRemoved map[string]string
		if hadSubcommands {
			childRemoved = removeCommands(child, path, shouldRemove)
		}

		if shouldRemove(path) {
			if removed == nil {
				removed = map[string]string{}
			}
			removed[name] = name
			for _, alias := range child.Aliases {
				removed[alias] = name
			}
			parent.RemoveCommand(child)
			parent.Long = dropCommandLines(parent.Long, parent.CommandPath()+" "+name)
		} else if hadSubcommands {
			setRemovedSubcommands(child, childRemoved)
			if !child.Runnable() {
				rejectUnknownSubcommandsWithRemoved(child, childRemoved)
			} else if len(childRemoved) > 0 {
				wrapArgsWithRemoved(child, childRemoved)
			}
		}
	}
	return removed
}

// rejectUnknownSubcommands makes a non-Runnable command group Runnable with an
// Args validator (matching hubCmd, configCmd, artifactCmd, and messagePolicyCmd)
// so Cobra rejects unknown subcommands with "unknown command" (plus Cobra's
// "Did you mean ...?" suggestions where available) and a non-zero exit instead
// of falling through to parent help with exit 0. Bare "<group>" and
// "<group> help ..." still print help via pflag.ErrHelp before
// PersistentPreRunE runs.
func rejectUnknownSubcommands(cmd *cobra.Command) {
	rejectUnknownSubcommandsWithRemoved(cmd, nil)
}

func rejectUnknownSubcommandsWithRemoved(cmd *cobra.Command, removed map[string]string) {
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2
	}
	cmd.Args = func(c *cobra.Command, args []string) error {
		if len(args) == 0 || args[0] == "help" {
			return pflag.ErrHelp
		}
		if canonical, ok := removed[args[0]]; ok {
			return &agentModeUnavailableError{command: c.CommandPath() + " " + canonical}
		}
		return unknownSubcommandError(c, args[0])
	}
	cmd.Run = func(*cobra.Command, []string) {}
}

// unknownSubcommandError formats Cobra's standard unknown-command error for
// cmd, including "Did you mean this?" suggestions whenever Cobra offers them.
// SuggestionsFor considers only available (non-hidden) subcommands, so hidden
// subcommand names are never revealed.
func unknownSubcommandError(cmd *cobra.Command, arg string) error {
	var sb strings.Builder
	if !cmd.DisableSuggestions && cmd.SuggestionsMinimumDistance > 0 {
		if suggestions := cmd.SuggestionsFor(arg); len(suggestions) > 0 {
			sb.WriteString("\n\nDid you mean this?\n")
			for _, s := range suggestions {
				_, _ = fmt.Fprintf(&sb, "\t%v\n", s)
			}
		}
	}
	return fmt.Errorf("unknown command %q for %q%s", arg, cmd.CommandPath(), sb.String())
}

// rejectUnknownSubcommandsInTree walks every descendant of root (leaving root
// itself untouched so Cobra's own root handling and non-Runnable root usage
// stay intact) and attaches rejectUnknownSubcommands to every non-Runnable
// command group. Hidden groups are walked too so they still reject unknown
// subcommands without revealing hidden children.
func rejectUnknownSubcommandsInTree(root *cobra.Command) {
	var walk func(parent *cobra.Command)
	walk = func(parent *cobra.Command) {
		for _, child := range parent.Commands() {
			if child.Name() == "help" {
				continue
			}
			if child.HasSubCommands() {
				if !child.Runnable() {
					rejectUnknownSubcommands(child)
				}
				walk(child)
			}
		}
	}
	walk(root)
}

// wrapArgsWithRemoved wraps an already-Runnable command's Args validator so
// that when the original validator rejects positional arguments (i.e. the
// command does not accept positional args of its own) and args[0] names a
// subcommand removed in agent mode, it reports errNotAvailableInAgentMode
// instead of "unknown command".
func wrapArgsWithRemoved(cmd *cobra.Command, removed map[string]string) {
	origArgs := cmd.Args
	cmd.Args = func(c *cobra.Command, args []string) error {
		var origErr error
		if origArgs != nil {
			origErr = origArgs(c, args)
		}
		if origErr != nil && !errors.Is(origErr, pflag.ErrHelp) && len(args) > 0 {
			if canonical, ok := removed[args[0]]; ok {
				return &agentModeUnavailableError{command: c.CommandPath() + " " + canonical}
			}
		}
		return origErr
	}
}

// dropCommandLines removes the lines of a command's long help that show
// the usage of a removed subcommand, so the help does not list a command
// that is not available. A line matches when, after leading spaces, it is
// usage (for example "scion artifact share") or starts with usage and a
// space.
func dropCommandLines(long, usage string) string {
	if !strings.Contains(long, usage) {
		return long
	}
	lines := strings.Split(long, "\n")
	kept := lines[:0]
	for _, l := range lines {
		t := strings.TrimLeft(l, " \t")
		if t == usage || strings.HasPrefix(t, usage+" ") {
			continue
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "\n")
}
