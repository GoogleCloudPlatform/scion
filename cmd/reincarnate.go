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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/spf13/cobra"
)

var (
	reincarnateHandoffFile     string
	reincarnateDryRun          bool
	reincarnateHandoffTemplate bool
	reincarnateBroker          string
	reincarnateForce           bool

	// Patch flags (ptone/scion#3302).
	reincarnateServiceAccount string
	reincarnateRole           string
	reincarnateModel          string
	reincarnateThinkingLevel  string
	reincarnateHarnessAuth    string
	reincarnateImage          string
	reincarnateHarness        string
)

// reincarnateFiveLineContract is the design §3.9 self-migration contract,
// verbatim, stated both in `--help` (embedded in Long below) and usable
// wherever the exact wording needs to be pinned (golden tests). It is a
// plain (not raw) string literal because it contains backtick-quoted
// commands.
const reincarnateFiveLineContract = "1. Commit and push your branch.\n" +
	"2. Write a handoff file.\n" +
	"3. Run `scion reincarnate --dry-run` to see what changes.\n" +
	"4. Run `scion reincarnate --handoff-file <f>`.\n" +
	"5. Do nothing after that call; your container will be stopped.\n"

// reincarnateHandoffTemplateText is the embedded handoff template printed by
// `scion reincarnate --handoff-template` (design §3.9). Its section order
// and names follow §3.9's "Handoff template sections" list; the prose under
// each heading is derived from the prior-art handoff at
// /scion-volumes/scratchpad/integration-design-handoff.md, generalized away
// from that document's specific project and role.
const reincarnateHandoffTemplateText = `# Reincarnation handoff

Prepared by the outgoing generation, for the generation that replaces it.

## Role charter

What this role is for and what it owns. State the charter in your own words
so the next generation does not have to re-derive it from scattered
messages.

## Immediate active work (status, next action)

The current status of the work in progress, and the concrete next action to
take first.

## Canonical files and artifacts

Absolute paths to the design docs, reports, and scratchpad files the next
generation needs to read before acting. Note which one is authoritative if
they disagree.

## Authority and ownership (who to ask, who can approve)

Who owns this work, who can approve changes or exceptions, and who to
escalate to if blocked.

## Live conversations (conv ids) and counterparties

Conversation IDs you are actively part of, and who is on the other end of
each, so the next generation can pick the threads back up.

## Children agents and their state

Any agents you created or supervise: their names, roles, and current
status.

## Pending waits and scheduled events

Anything you are waiting on (a reply, another agent, a scheduled event),
and when to expect it.

## Open questions to humans (already asked and not yet asked)

Questions you have already asked and are waiting on an answer for, and
questions you have not yet asked but the next generation should raise.

## Operating constraints and lessons learned

Active constraints, gotchas, or user decisions in force that are not obvious
from the code, design docs, or installed skills. Reference skills by name
instead of restating them.

## Do not redo

Work that is already done. Redoing it would waste time or cause harm — for
example, re-sending a message, re-running a destructive operation, or
re-opening a decision that is already settled.
`

// reincarnateCmd represents the `scion reincarnate` command (design
// /scion-volumes/scratchpad/projects/agent-migrate/design.md §3.2): stop an
// agent, re-resolve its configuration against the current template/harness
// catalog, and start a fresh generation with the same identity, handing it
// an agent-authored handoff as its first task. The patch flags
// (--service-account, --role, --model, --thinking-level, --harness-auth,
// --image; ptone/scion#3302) change those settings on the new generation.
var reincarnateCmd = &cobra.Command{
	Use:   "reincarnate [agent]",
	Short: "Migrate an agent to a fresh generation (new template/config, same identity)",
	Long: `Reincarnate stops an agent, re-resolves its configuration against the
current template and harness-config catalog, and starts a new generation
with the same agent ID and slug. The new generation's first task is a
hub-built preamble plus the handoff you provide with --handoff-file.

Run with no argument inside an agent container to migrate yourself
(self-migration); a handoff file is required in that case, since there is no
one else to describe the work in progress. When migrating another agent, the
handoff is optional.

Self-migration follows this contract:

` + reincarnateFiveLineContract + `
Run ` + "`scion reincarnate --handoff-template`" + ` to print the handoff's expected
sections.

Use --dry-run to see the planned changes (template, image, harness config,
model, env keys, branch) without migrating anything.

Patch flags change a setting on the new generation, and later
reincarnations keep the new value: --harness, --service-account, --role,
--model, --thinking-level, --harness-auth and --image. --service-account and --role
get the same access checks as create. --dry-run shows the old and new
value of each patched setting. An agent that patches itself needs the
agent lifecycle permission, and can lower its own role but not raise it.

To reincarnate another agent you must be able to delegate its role. The
agent keeps its existing delegator unless you change its role with --role;
then you become its recorded delegator. A user also becomes the
recorded delegator, without a role change, of an agent whose delegation
chain has no recorded provenance (for example after a hub upgrade), which
clears its ceiling_unrecorded denial.

Use --broker <name|id> to move the agent to another runtime broker. Both
brokers must mount the same NFS export, the agent's workspace must be on
that export, and both brokers must support agent move and be online. The
workspace stays where it is; the agent home is regenerated on the target,
and the handoff carries continuity. The CLI runs a dry run first: an
ineligible move is refused before anything changes, and the CLI prints the
failing check (a broker you cannot see is reported as not found). Add
--dry-run to see every check. Targeting a broker that does not serve the
project yet needs project update, plus broker read and dispatch unless the
broker auto-provides; an agent can move itself only to a broker that
already serves its project. Runtime Brokers must already be linked to
the project before moving agents onto them. Patch flags other than --harness combine with
--broker. See "Moving an Agent to Another Runtime Broker" in the
multi-broker docs.

Use --harness <harness-config> to move the agent to another harness config
(for example from claude to codex) in place, keeping its ID, slug,
workspace, branch, conversations and history. The agent's home directory
is deleted and rebuilt exactly as for a new agent with that harness
config: the harness session and transcripts, memory edits, tools and
caches installed in the home, shell history and dotfile edits are lost,
and there is no rollback. The handoff is the only continuity, so write a
complete one. An explicit image, model or harness auth of the old harness
is dropped unless you pass --image, --model or --harness-auth again
(--harness-auth none runs the new harness without credentials). Run with
--dry-run first: it shows the plan and the home-reset warning without
changing anything. The real command shows the same warning but does not
ask for confirmation. --harness needs the hub.reincarnate_harness_switch
experiment, cannot be combined with --broker, and is supported on the
runtimes the agent's Runtime Broker advertises for home reset.`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 {
			return fmt.Errorf("accepts at most 1 argument (agent name)")
		}
		return nil
	},
	ValidArgsFunction: getAgentNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		// --handoff-template is a pure, local, offline operation (design
		// §3.9: "The template is embedded in the CLI binary, not stored as a
		// skill file"): it never needs a hub connection or a resolved
		// target, so it is handled before any of that and short-circuits
		// the rest of RunE regardless of other flags or arguments.
		if reincarnateHandoffTemplate {
			_, err := fmt.Fprint(cmd.OutOrStdout(), reincarnateHandoffTemplateText)
			return err
		}

		if err := validateReincarnatePatchFlags(); err != nil {
			return err
		}
		if err := validateReincarnateForceFlag(reincarnateForce, reincarnateBroker); err != nil {
			return err
		}

		agentName, isSelf, err := resolveReincarnateTarget(args, os.Getenv("SCION_AGENT_NAME"), reincarnateHandoffFile != "", reincarnateDryRun)
		if err != nil {
			return err
		}

		var handoff string
		if reincarnateHandoffFile != "" {
			data, err := os.ReadFile(reincarnateHandoffFile)
			if err != nil {
				return fmt.Errorf("failed to read --handoff-file: %w", err)
			}
			handoff = string(data)
		}

		hubCtx, err := requireHub(projectPath)
		if err != nil {
			return err
		}
		return reincarnateAgentViaHub(hubCtx, agentName, handoff, isSelf)
	},
}

// resolveReincarnateTarget implements the self/handoff-required rule
// (design §3.4 Amendment A3.11): resolve the target agent name
// from the positional arg or $SCION_AGENT_NAME, decide whether this is a
// self-migration, and require a handoff for one — unless this is a dry run,
// which migrates nothing and so has nothing to hand off. Split out from RunE
// so the decision itself (no cobra, no file I/O, no hub client) is directly
// testable.
func resolveReincarnateTarget(args []string, selfName string, hasHandoffFile, dryRun bool) (agentName string, isSelf bool, err error) {
	if len(args) == 1 {
		agentName = api.Slugify(args[0])
	} else {
		if selfName == "" {
			return "", false, newUsageError("specify an agent name, or run this inside an agent container to migrate yourself")
		}
		agentName = api.Slugify(selfName)
	}

	isSelf = selfName != "" && api.Slugify(selfName) == agentName

	if isSelf && !hasHandoffFile && !dryRun {
		return "", false, fmt.Errorf("self-migration requires --handoff-file: run `scion reincarnate --handoff-template` to see the expected sections, write your handoff, then pass it with --handoff-file")
	}

	return agentName, isSelf, nil
}

func reincarnateAgentViaHub(hubCtx *HubContext, agentName, handoff string, isSelf bool) error {
	PrintUsingHub(hubCtx.Endpoint)

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	agentSvc := hubCtx.Client.ProjectAgents(projectID)

	req := &hubclient.ReincarnateAgentRequest{
		Handoff:      handoff,
		DryRun:       reincarnateDryRun,
		TargetBroker: reincarnateBroker,
		ForceMove:    reincarnateForce,
	}
	applyReincarnatePatchFlags(req)
	wantPatched := requestedPatchFields(req)

	// A real patched or --broker request is preceded by a dry run of the
	// same request (patch and target broker included). A hub that predates
	// the patch fields ignores serviceAccount, role and thinkingLevel and
	// would run an unpatched reincarnation; a hub that does not know
	// --broker would ignore it and run a real in-place reincarnation. So
	// the dry run must show the patch applied, and for --broker come back
	// as a move (a target broker, and a verdict when the target is another
	// broker); a refused move prints its verdict.
	if !reincarnateDryRun && (len(wantPatched) > 0 || reincarnateBroker != "") {
		probe := *req
		probe.DryRun = true
		if reincarnateBroker != "" {
			statusf("Checking that '%s' can move to broker '%s'...\n", agentName, reincarnateBroker)
		}
		probeResp, err := agentSvc.Reincarnate(ctx, agentName, &probe)
		if err != nil {
			if v := moveVerdictFromError(err); v != nil && !isJSONOutput() {
				printMoveVerdict(os.Stderr, v)
			}
			// On stderr in both output modes: an agent moving itself
			// usually runs with --json, and it must amend the handoff.
			printMoveForceHint(os.Stderr, err, reincarnateForce)
			if herr := harnessNotSupportedError(err, req.HarnessConfig); herr != nil {
				return wrapHubError(herr)
			}
			if perr := patchNeedsUpdateError(err, wantPatched, hubCtx.CredentialKind); perr != nil {
				return wrapHubError(perr)
			}
			if reincarnateBroker != "" {
				return wrapHubError(fmt.Errorf("the move to broker '%s' is not possible: %w", reincarnateBroker, err))
			}
			return wrapHubError(fmt.Errorf("failed to reincarnate agent via Hub: %w", err))
		}
		if err := checkHubAppliedPatch(wantPatched, probeResp); err != nil {
			return err
		}
		if err := checkMoveHandshakeResponse(reincarnateBroker, probeResp); err != nil {
			return err
		}
		if err := checkHubSupportsForce(reincarnateForce, probeResp); err != nil {
			return err
		}
	}

	if reincarnateDryRun {
		statusf("Resolving reincarnation plan for '%s'...\n", agentName)
	} else if isSelf {
		statusf("Reincarnating '%s' (self-migration)...\n", agentName)
	} else {
		statusf("Reincarnating '%s'...\n", agentName)
	}

	resp, err := agentSvc.Reincarnate(ctx, agentName, req)
	if err != nil {
		if v := moveVerdictFromError(err); v != nil && !isJSONOutput() {
			printMoveVerdict(os.Stderr, v)
		}
		printMoveForceHint(os.Stderr, err, reincarnateForce)
		if apiclient.IsConflictError(err) && moveVerdictFromError(err) == nil {
			// The hub refuses with 409 for several reasons (a pending
			// reincarnation, a start in progress, a concurrent write); its
			// message names which, so the prefix must not claim one.
			return wrapHubError(fmt.Errorf("cannot reincarnate '%s' now: %w", agentName, err))
		}
		if herr := harnessNotSupportedError(err, req.HarnessConfig); herr != nil {
			return wrapHubError(herr)
		}
		if perr := patchNeedsUpdateError(err, wantPatched, hubCtx.CredentialKind); perr != nil {
			return wrapHubError(perr)
		}
		return wrapHubError(fmt.Errorf("failed to reincarnate agent via Hub: %w", err))
	}

	if err := checkHubSupportsMove(reincarnateBroker, resp); err != nil {
		return err
	}
	// A dry run is its own handshake: an old hub ignores --force.
	if reincarnateDryRun {
		if err := checkHubSupportsForce(reincarnateForce, resp); err != nil {
			return err
		}
	}
	if err := checkHubAppliedPatch(wantPatched, resp); err != nil {
		if !reincarnateDryRun {
			// The dry-run probe passed, but the real request reached a hub
			// that did not apply the patch (e.g. a rolling upgrade): the
			// reincarnation is already running, without the patch.
			return fmt.Errorf("the reincarnation of '%s' started without the requested changes (%s): the hub that accepted it does not support reincarnate patch flags; upgrade the hub, then reincarnate again with the flags",
				agentName, strings.Join(wantPatched, ", "))
		}
		return err
	}

	if isJSONOutput() {
		return outputJSON(resp)
	}

	if resp.MoveVerdict != nil {
		printMoveVerdict(os.Stdout, resp.MoveVerdict)
		if reincarnateForce && resp.MoveVerdict.TransferMode == moveTransferModeExport {
			fmt.Println("--force was not needed: the workspace is carried through the shared NFS export.")
		} else if reincarnateForce && resp.MoveVerdict.TransferMode == moveTransferModeBundle {
			fmt.Println("--force was not needed: the workspace and home are copied through hub storage.")
		}
	}
	printReincarnationPlan(resp.Plan)

	if reincarnateDryRun {
		fmt.Println("\nDry run only; nothing was changed.")
		return nil
	}

	fmt.Printf("\nAgent '%s' is reincarnating: generation %d, state=%s.\n", agentName, resp.Generation, resp.State)
	if isSelf {
		fmt.Println("This container will be stopped shortly as part of the migration.")
	}
	return nil
}

// validateReincarnatePatchFlags checks the patch flag values locally, with
// create's rules, before any hub call.
func validateReincarnatePatchFlags() error {
	if err := validateAgentRole(reincarnateRole); err != nil {
		return asUsageError(err)
	}
	if err := validateReincarnateHarnessFlags(reincarnateHarness, reincarnateHarnessAuth, reincarnateBroker); err != nil {
		return asUsageError(err)
	}
	// "none" is accepted only with --harness (validated above).
	if reincarnateHarness == "" || reincarnateHarnessAuth != harnessAuthNone {
		if err := validateHarnessAuthFlag(reincarnateHarnessAuth); err != nil {
			return asUsageError(err)
		}
	}
	_, err := reincarnateThinkingLevelPatch()
	return err
}

// harnessAuthNone is the --harness-auth value that runs a harness without
// credentials; reincarnate accepts it only with --harness.
const harnessAuthNone = "none"

// validateReincarnateHarnessFlags checks --harness locally: a single
// harness-config name (the hub's rule), not combined with --broker, and
// --harness-auth none only with it.
func validateReincarnateHarnessFlags(harnessConfig, harnessAuth, broker string) error {
	if harnessConfig == "" {
		if harnessAuth == harnessAuthNone {
			return fmt.Errorf("--harness-auth none is only accepted with --harness")
		}
		return nil
	}
	if !api.IsSingleNameComponent(harnessConfig) {
		return fmt.Errorf("invalid --harness value %q: must be a single harness-config name", harnessConfig)
	}
	if broker != "" {
		return fmt.Errorf("--harness cannot be combined with --broker: move the agent and switch its harness in separate reincarnations")
	}
	return nil
}

// harnessNotSupportedError explains the 400 an old hub gives a --harness
// request (it predates the field: "config overrides are not yet
// supported"). It returns nil for any other error, or without --harness.
func harnessNotSupportedError(err error, harnessConfig string) error {
	if harnessConfig == "" || err == nil || !strings.Contains(err.Error(), "not yet supported") {
		return nil
	}
	return fmt.Errorf("this hub does not support --harness; upgrade the hub: %w", err)
}

// reincarnateThinkingLevelChanged reports whether --thinking-level was set
// on the command line. It is wired to the flag set in init, which avoids an
// initialization cycle through reincarnateCmd.
var reincarnateThinkingLevelChanged = func() bool { return false }

// reincarnateThinkingLevelPatch returns the --thinking-level patch value: nil
// when the flag is unset (no patch), otherwise the integer level parsed the
// way start parses it (0-100 or low/medium/high/max). An explicitly set
// empty value is parsed, so it fails. Invalid values are usage errors.
func reincarnateThinkingLevelPatch() (*int, error) {
	if reincarnateThinkingLevel == "" && !reincarnateThinkingLevelChanged() {
		return nil, nil
	}
	level, err := parseThinkingLevel(reincarnateThinkingLevel)
	if err != nil {
		return nil, err
	}
	return &level, nil
}

// applyReincarnatePatchFlags copies the patch flags onto req. The model is
// normalized the way start/create normalize --model.
func applyReincarnatePatchFlags(req *hubclient.ReincarnateAgentRequest) {
	req.ServiceAccount = reincarnateServiceAccount
	req.Role = reincarnateRole
	req.Image = reincarnateImage
	req.HarnessAuth = reincarnateHarnessAuth
	req.HarnessConfig = reincarnateHarness
	if reincarnateModel != "" {
		req.Model = config.NormalizeModelAlias(reincarnateModel)
	}
	// Validated by validateReincarnatePatchFlags before any request.
	if tl, err := reincarnateThinkingLevelPatch(); err == nil {
		req.ThinkingLevel = tl
	}
}

// requestedPatchFields lists the patch fields req sets, using the hub's
// field names in its display order (ReincarnationPlan.Patched).
func requestedPatchFields(req *hubclient.ReincarnateAgentRequest) []string {
	var out []string
	add := func(set bool, name string) {
		if set {
			out = append(out, name)
		}
	}
	add(req.HarnessConfig != "", "harness")
	add(req.ServiceAccount != "", "serviceAccount")
	add(req.Role != "", "role")
	add(req.Image != "", "image")
	add(req.Model != "", "model")
	add(req.ThinkingLevel != nil, "thinkingLevel")
	add(req.HarnessAuth != "", "harnessAuth")
	return out
}

// patchNeedsUpdateError explains a 403 from the hub's patch-flag gate
// (decision D4): the flags need agent update permission on top of
// lifecycle. A user access token (UAT, sent as SCION_HUB_TOKEN) carries
// that permission only with the agent:update scope, so a UAT caller is told
// to use a token with that scope or to sign in; any other caller is told it
// needs agent.update on the agent. Returns nil for any other error.
func patchNeedsUpdateError(err error, wantPatched []string, cred hubsync.CredentialKind) error {
	if len(wantPatched) == 0 || !apiclient.IsForbiddenError(err) || !strings.Contains(err.Error(), "agent.update") {
		return nil
	}
	if cred == hubsync.CredentialKindHubToken {
		return fmt.Errorf("reincarnate patch flags need permission to update the agent, not just to reincarnate it. "+
			"A user access token (UAT) needs the agent:update scope to use patch flags: use a token with that scope, "+
			"sign in with 'scion hub auth login' and retry, or reincarnate without the flags: %w", err)
	}
	return fmt.Errorf("reincarnate patch flags need permission to update the agent (agent.update), not just to reincarnate it. "+
		"Ask a project admin to grant you agent.update on this agent, or reincarnate without the flags: %w", err)
}

// checkHubAppliedPatch fails when the response's plan does not list every
// requested patch field: the hub ignored them.
func checkHubAppliedPatch(want []string, resp *hubclient.ReincarnateAgentResponse) error {
	if len(want) == 0 {
		return nil
	}
	got := map[string]bool{}
	if resp != nil {
		for _, f := range resp.Plan.Patched {
			got[f] = true
		}
	}
	for _, f := range want {
		if !got[f] {
			return fmt.Errorf("this hub does not support reincarnate patch flags; upgrade the hub")
		}
	}
	return nil
}

// checkMoveHandshakeResponse checks the dry run that precedes a real
// --broker request: the hub must support --broker (a target broker in the
// answer, and a verdict for a target other than the agent's current
// broker). It does nothing without --broker.
func checkMoveHandshakeResponse(broker string, resp *hubclient.ReincarnateAgentResponse) error {
	if broker == "" {
		return nil
	}
	if err := checkHubSupportsMove(broker, resp); err != nil {
		return err
	}
	if resp.SourceBrokerID != resp.TargetBrokerID && resp.MoveVerdict == nil {
		return fmt.Errorf("this hub does not support --broker; upgrade the hub")
	}
	return nil
}

// validateReincarnateForceFlag checks --force locally, before any request:
// it only applies to a move to another broker.
func validateReincarnateForceFlag(force bool, broker string) error {
	if force && broker == "" {
		return newUsageError("--force needs --broker: it only applies to a move to another broker")
	}
	return nil
}

// checkHubSupportsForce checks a --force dry run answered for a target
// other than the agent's current broker: the verdict must name a transfer
// mode. A hub that predates --force ignores it and never sets one, so a
// move it allows would be an ordinary export move without the caller
// knowing whether --force was understood.
func checkHubSupportsForce(force bool, resp *hubclient.ReincarnateAgentResponse) error {
	if !force || resp == nil || resp.SourceBrokerID == resp.TargetBrokerID {
		return nil
	}
	if resp.MoveVerdict == nil || resp.MoveVerdict.TransferMode == "" {
		return fmt.Errorf("this hub does not support --force; upgrade the hub")
	}
	return nil
}

// Move verdict values the CLI renders specially.
const (
	moveCheckResultWaived         = "waived"
	moveCheckWorkspaceRecreatable = "workspace_recreatable"
	moveTransferModeExport        = "export"
	moveTransferModeBundle        = "bundle"
	moveTransferModeRecreate      = "recreate"
)

// moveForceHint is the warning printed, on stderr in both human and --json
// output, when a move refused without --force could be made with it: a
// forced move keeps only what the handoff carries, so the caller (often the
// agent itself) can put what matters into the handoff before re-running.
const moveForceHint = "A forced move does not preserve this agent's home or workspace: it restarts on the target with a fresh home and the target's workspace. " +
	"Put anything worth keeping into the handoff, then re-run with --force (preview with --dry-run --force)."

// printMoveForceHint prints moveForceHint when a move refused without
// --force carries forceWouldApply in its error details: the hub decides
// when a forced move would apply.
func printMoveForceHint(w io.Writer, err error, force bool) {
	if force {
		return
	}
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.Details == nil {
		return
	}
	if would, _ := apiErr.Details["forceWouldApply"].(bool); would {
		_, _ = fmt.Fprintln(w, moveForceHint)
	}
}

// checkHubSupportsMove fails a --broker request whose response has no
// target broker: the hub ignored --broker, so its plan is for the current
// broker, not the requested one.
func checkHubSupportsMove(broker string, resp *hubclient.ReincarnateAgentResponse) error {
	if broker != "" && (resp == nil || resp.TargetBrokerID == "") {
		return fmt.Errorf("this hub does not support --broker; upgrade the hub")
	}
	return nil
}

// moveVerdictFromError returns the move eligibility verdict carried in a
// refused reincarnate request's error details, or nil.
func moveVerdictFromError(err error) *hubclient.MoveVerdict {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.Details == nil {
		return nil
	}
	raw, ok := apiErr.Details["verdict"]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var v hubclient.MoveVerdict
	if err := json.Unmarshal(b, &v); err != nil || len(v.Checks) == 0 {
		return nil
	}
	return &v
}

// printMoveVerdict renders a move eligibility verdict: the brokers, the
// resolved target profile (or target runtime for a flat Runtime Broker),
// the transfer mode, each check's result, and what the move keeps, carries,
// recreates and loses.
func printMoveVerdict(w io.Writer, v *hubclient.MoveVerdict) {
	ref := func(b hubclient.MoveBrokerRef) string {
		if b.Name != "" {
			return fmt.Sprintf("%s (%s)", b.Name, b.ID)
		}
		return b.ID
	}
	_, _ = fmt.Fprintf(w, "Move eligibility: %s -> %s\n", ref(v.SourceBroker), ref(v.TargetBroker))
	if v.Profile != "" {
		_, _ = fmt.Fprintf(w, "  %-28s %s (%s)\n", "Target profile:", v.Profile, valueOrNone(v.RuntimeType))
	} else if v.RuntimeType != "" {
		_, _ = fmt.Fprintf(w, "  %-28s %s\n", "Target runtime:", v.RuntimeType)
	}
	switch v.TransferMode {
	case "":
	case moveTransferModeExport:
		_, _ = fmt.Fprintf(w, "  %-28s %s\n", "Transfer mode:", "export (the workspace is carried through the shared NFS export)")
	case moveTransferModeBundle:
		desc := "bundle (workspace and home are copied through hub storage)"
		if v.BundleEstimate != nil {
			total := v.BundleEstimate.WorkspaceBytes + v.BundleEstimate.HomeBytes
			desc = fmt.Sprintf("bundle (workspace and home are copied through hub storage (~%s))", formatMoveBundleSize(total))
		}
		_, _ = fmt.Fprintf(w, "  %-28s %s\n", "Transfer mode:", desc)
	case moveTransferModeRecreate:
		_, _ = fmt.Fprintf(w, "  %-28s %s\n", "Transfer mode:", "recreate (the workspace is recreated on the target)")
	default:
		_, _ = fmt.Fprintf(w, "  %-28s %s\n", "Transfer mode:", v.TransferMode)
	}
	for _, c := range v.Checks {
		result := c.Result
		if result == moveCheckResultWaived && v.TransferMode != moveTransferModeBundle {
			result = "waived (--force)"
		}
		msg := c.Message
		// The hub passes workspace_recreatable without a message when the
		// workspace is not recreated (an export move, or a refusal before
		// recreate was considered); say why.
		if c.Name == moveCheckWorkspaceRecreatable && c.Result == "passed" && msg == "" && v.TransferMode != moveTransferModeRecreate {
			msg = "not needed (workspace carried by the shared export)"
		}
		line := fmt.Sprintf("  %-28s %s", c.Name+":", result)
		if msg != "" {
			line += " - " + msg
		}
		_, _ = fmt.Fprintln(w, line)
	}
	printMoveConsequences(w, v.Consequences)
	if v.TransferMode == moveTransferModeRecreate {
		_, _ = fmt.Fprintln(w, "Uncommitted and unpushed work in the agent's workspace will not survive this move.")
	}
	if v.BundleUnavailable != "" && (!v.Eligible || v.TransferMode == moveTransferModeRecreate) {
		_, _ = fmt.Fprintf(w, "bundle transfer unavailable: %s\n", v.BundleUnavailable)
	}
}

func formatMoveBundleSize(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// printMoveConsequences prints a verdict's consequences grouped by kind:
// kept, carried, recreated, lost, then any kind this CLI does not know.
func printMoveConsequences(w io.Writer, cs []hubclient.MoveConsequence) {
	if len(cs) == 0 {
		return
	}
	order := []string{"kept", "carried", "recreated", "lost"}
	for _, c := range cs {
		if !slices.Contains(order, c.Kind) {
			order = append(order, c.Kind)
		}
	}
	_, _ = fmt.Fprintln(w, "Move consequences:")
	for _, kind := range order {
		for _, c := range cs {
			if c.Kind == kind {
				_, _ = fmt.Fprintf(w, "  %-10s %s: %s\n", kind, c.Item, c.Text)
			}
		}
	}
}

// printReincarnationPlan renders a ReincarnationPlan as plain text: old vs
// new for each scalar field, added/removed/changed env key names (never
// values, per design §3.2), the resolved branch, and any warnings from a
// legacy-agent CreateInputs reconstruction.
func printReincarnationPlan(plan hubclient.ReincarnationPlan) {
	fprintReincarnationPlan(os.Stdout, os.Stderr, plan)
}

func fprintReincarnationPlan(w, errW io.Writer, plan hubclient.ReincarnationPlan) {
	printFormatted := func(label, oldVal, newVal, reason string, unchanged bool) {
		if unchanged {
			if reason != "" {
				_, _ = fmt.Fprintf(w, "  %-14s %s (unchanged; %s)\n", label+":", newVal, reason)
				return
			}
			_, _ = fmt.Fprintf(w, "  %-14s %s (unchanged)\n", label+":", newVal)
			return
		}
		if reason != "" {
			_, _ = fmt.Fprintf(w, "  %-14s %s -> %s (%s)\n", label+":", oldVal, newVal, reason)
			return
		}
		_, _ = fmt.Fprintf(w, "  %-14s %s -> %s\n", label+":", oldVal, newVal)
	}
	printChange := func(label string, c hubclient.FieldChange) {
		printFormatted(label, valueOrNone(c.Old), valueOrNone(c.New), c.Reason, c.Old == c.New)
	}

	_, _ = fmt.Fprintln(w, "Reincarnation plan:")
	printChange("Template", plan.Template)
	printChange("Image", plan.Image)
	if plan.Harness != nil {
		printChange("Harness", *plan.Harness)
	}
	oldHCName, newHCName := plan.HarnessName, plan.HarnessName
	if plan.Harness != nil {
		oldHCName = plan.Harness.Old
		if plan.Harness.New != "" {
			newHCName = plan.Harness.New
		}
	}
	formatHarnessCfg := func(name, hash string) string {
		if name != "" && hash != "" {
			return name + " " + hash
		}
		if name != "" {
			return name
		}
		return valueOrNone(hash)
	}
	printFormatted("Harness cfg",
		formatHarnessCfg(oldHCName, plan.HarnessCfg.Old),
		formatHarnessCfg(newHCName, plan.HarnessCfg.New),
		plan.HarnessCfg.Reason,
		oldHCName == newHCName && plan.HarnessCfg.Old == plan.HarnessCfg.New,
	)
	printChange("Model", plan.Model)
	thinking := hubclient.FieldChange{}
	if plan.ThinkingLevel != nil {
		thinking = *plan.ThinkingLevel
	}
	printFormatted("Thinking",
		formatPlanThinkingLevel(thinking.Old),
		formatPlanThinkingLevel(thinking.New),
		thinking.Reason,
		thinking.Old == thinking.New,
	)
	printPatch := func(label string, c *hubclient.FieldChange) {
		if c != nil {
			printChange(label, *c)
		}
	}
	printPatch("Role", plan.Role)
	printPatch("Service acct", plan.ServiceAccount)
	printPatch("Harness auth", plan.HarnessAuth)
	_, _ = fmt.Fprintf(w, "  %-14s %s\n", "Branch:", valueOrNone(plan.Branch))

	if len(plan.EnvKeys.Added) > 0 {
		_, _ = fmt.Fprintf(w, "  Env added:     %s\n", strings.Join(plan.EnvKeys.Added, ", "))
	}
	if len(plan.EnvKeys.Removed) > 0 {
		_, _ = fmt.Fprintf(w, "  Env removed:   %s\n", strings.Join(plan.EnvKeys.Removed, ", "))
	}
	if len(plan.EnvKeys.Changed) > 0 {
		_, _ = fmt.Fprintf(w, "  Env changed:   %s\n", strings.Join(plan.EnvKeys.Changed, ", "))
	}
	if len(plan.PendingApplied) > 0 {
		_, _ = fmt.Fprintf(w, "  Pending edits: %s\n", strings.Join(plan.PendingApplied, ", "))
	}
	if len(plan.PendingSkipped) > 0 {
		_, _ = fmt.Fprintln(w, "  Pending skipped:")
		for _, s := range plan.PendingSkipped {
			_, _ = fmt.Fprintf(w, "    - %s: %s\n", s.Key, s.Reason)
		}
	}

	warnings := plan.Warnings
	if plan.HomeReset && len(warnings) > 0 {
		// The hub puts the home-reset warning first; the CLI only adds
		// emphasis, so every client shows the same wording.
		printHomeResetWarning(errW, warnings[0])
		warnings = warnings[1:]
	}
	for _, warn := range warnings {
		_, _ = fmt.Fprintf(errW, "Warning: %s\n", warn)
	}
}

// formatPlanThinkingLevel renders a plan thinking level for dry-run output:
// empty falls back to valueOrNone, canonical shorthand levels (25/50/75/100)
// render as their effort names (low/medium/high/max), and other integer levels
// render verbatim.
func formatPlanThinkingLevel(v string) string {
	switch strings.TrimSpace(v) {
	case "":
		return valueOrNone("")
	case "25":
		return "low"
	case "50":
		return "medium"
	case "75":
		return "high"
	case "100":
		return "max"
	default:
		return v
	}
}

// printHomeResetWarning prints the hub's home-reset warning as a prominent
// block: "!!" before its first line, wrapped and indented.
func printHomeResetWarning(w io.Writer, text string) {
	const width = 96
	prefix := "!! "
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(prefix)+len(line)+1+len(word) > width {
			_, _ = fmt.Fprintf(w, "%s%s\n", prefix, line)
			prefix, line = "   ", ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		_, _ = fmt.Fprintf(w, "%s%s\n", prefix, line)
	}
}

// isReincarnateHandoffTemplateInvocation reports whether cmd is the
// `reincarnate` command with `--handoff-template` set (design Amendment
// A26.2 O1). root.go's PersistentPreRunE calls this to exempt the flag from
// the agent-container-context gate and the requires-project check: the flag
// is a pure local print (see RunE above) and must work anywhere. Compares by
// identity (cmd == reincarnateCmd), not by name, so no other command named
// "reincarnate" in some other subtree could ever match (Amendment A26.3 N3).
func isReincarnateHandoffTemplateInvocation(cmd *cobra.Command) bool {
	return cmd == reincarnateCmd && reincarnateHandoffTemplate
}

func init() {
	reincarnateCmd.Flags().StringVar(&reincarnateHandoffFile, "handoff-file", "", "File whose content becomes the new generation's first task (required for self-migration)")
	reincarnateCmd.Flags().BoolVar(&reincarnateDryRun, "dry-run", false, "Print the resolved reincarnation plan without migrating anything")
	reincarnateCmd.Flags().StringVar(&reincarnateBroker, "broker", "", "Move the agent to this runtime broker (name or ID). Uses a shared NFS export when available, or copies workspace and home through hub storage when bundle transfer is enabled. The move is dry-run first and refused if not eligible")
	reincarnateCmd.Flags().BoolVar(&reincarnateForce, "force", false, "With --broker, move even when the workspace cannot travel through a shared NFS export or bundle: when nothing better applies, the workspace is recreated on the target and uncommitted or unpushed work, the home and the harness session are lost. Run with --dry-run first to see exactly what is kept and lost")
	reincarnateCmd.Flags().BoolVar(&reincarnateHandoffTemplate, "handoff-template", false, "Print the handoff template and exit")
	reincarnateCmd.Flags().StringVar(&reincarnateServiceAccount, "service-account", "", "GCP service account for the new generation: its id, email or display name (same access checks as create)")
	reincarnateCmd.Flags().StringVar(&reincarnateRole, "role", "", "Agent role for the new generation: none, readonly, baseline, full (same access checks as create)")
	reincarnateCmd.Flags().StringVar(&reincarnateModel, "model", "", "Model for the new generation (aliases accepted)")
	reincarnateCmd.Flags().StringVar(&reincarnateThinkingLevel, "thinking-level", "", "Thinking level for the new generation: an integer 0-100, or low (25), medium (50), high (75), max (100)")
	reincarnateThinkingLevelChanged = func() bool { return reincarnateCmd.Flags().Changed("thinking-level") }
	reincarnateCmd.Flags().StringVar(&reincarnateHarnessAuth, "harness-auth", "", "Auth method for the new generation (api-key, oauth-token, auth-file, vertex-ai, bedrock; with --harness also none)")
	reincarnateCmd.Flags().StringVar(&reincarnateHarness, "harness", "", "Move the agent to this harness config; its home directory is deleted and rebuilt (no rollback). Run with --dry-run first to see the plan and warning")
	reincarnateCmd.Flags().StringVarP(&reincarnateImage, "image", "i", "", "Container image for the new generation")
	rootCmd.AddCommand(reincarnateCmd)
}
