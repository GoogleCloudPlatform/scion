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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
)

var (
	deleteStopped     bool
	deleteForce       bool
	deleteCleanupOnly bool
	deleteSelf        bool
)

// deleteCmd represents the delete command
var deleteCmd = &cobra.Command{
	Use:     "delete <agent> [agent...]",
	Aliases: []string{"rm"},
	Short:   "Delete one or more agents",
	Long: `Stop and remove one or more agent containers and their associated files and worktrees.

With a Hub, --force removes the agent from the Hub even when its runtime
broker cannot be reached or cannot resolve the agent, or when deleting the
agent would break the authority chain of live descendant agents. A forced
delete is permanent: it skips soft-delete retention, so the agent cannot be
restored. Runtime resources left on the broker (containers, worktrees)
may then need separate cleanup on that broker. --force does not override
an inconsistent saved placement, and does not purge an agent that is
already soft-deleted.

--force cannot be combined with --stopped; name the agents to
force-delete.

--cleanup-only removes only the agent's local files: its worktree, its
agent directory and, unless --preserve-branch is given, its git branch. Use
it when a delete went through on the Hub but the local cleanup failed. It
refuses while the Hub still has the agent (run 'scion delete <agent>'
instead). When the Hub cannot be checked (unreachable, or no Hub in use) it
refuses unless --force is given.

Inside an agent, if a named agent is the current agent (the one the
command runs in), the command refuses and deletes none of the named agents
unless --self is given. Other agents are deleted as usual. Outside an agent
container --self has no effect.`,
	ValidArgsFunction: getMultiAgentNames,
	Args: func(cmd *cobra.Command, args []string) error {
		if deleteStopped {
			if deleteCleanupOnly {
				return fmt.Errorf("--cleanup-only cannot be combined with --stopped; name the agents to clean up")
			}
			if deleteForce {
				return fmt.Errorf("--force cannot be combined with --stopped; name the agents to force-delete")
			}
			if len(args) > 0 {
				return fmt.Errorf("no arguments allowed when using --stopped")
			}
			return nil
		}
		if len(args) < 1 {
			return fmt.Errorf("requires at least 1 argument (agent name)")
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		// Normalize agent names to slugs for consistent lookup
		for i, a := range args {
			args[i] = api.Slugify(a)
		}

		// A target-hub profile refuses the flags that need local state,
		// and reads no local project (ptone/scion#4240).
		if err := checkProfileAgentFlags(cmd); err != nil {
			return err
		}
		if !hubProfileSelected() {
			projectDir, _ := config.GetResolvedProjectDir(projectPath)
			if preserveBranch && !util.IsGitRepoDir(projectDir) {
				statusln("Warning: --preserve-branch used outside a git repository; this flag has no effect.")
			}
		}

		if deleteCleanupOnly {
			hubCtx, hubErr := requireHub(projectPath)
			if err := refuseCurrentAgentTarget(args, hubProjectID(hubCtx), deleteSelf); err != nil {
				return err
			}
			return deleteAgentsCleanupOnly(hubCtx, hubErr, args)
		}

		hubCtx, err := requireHub(projectPath)
		if err != nil {
			return err
		}

		// Checked for every named agent before any delete, so a refusal
		// leaves all of them in place. With --stopped there are no named
		// agents, and the current agent is running, so it is never listed.
		if err := refuseCurrentAgentTarget(args, hubProjectID(hubCtx), deleteSelf); err != nil {
			return err
		}

		if deleteStopped {
			return deleteStoppedViaHub(hubCtx)
		}
		return deleteAgentsViaHub(hubCtx, args)
	},
}

// hubDeletePollConcurrency caps how many accepted (202) deletes
// deleteAgentsViaHub polls at once. Tests override it.
var hubDeletePollConcurrency = 4

// hubDeleteJob is one agent in a multi-agent hub delete.
type hubDeleteJob struct {
	name    string
	sent    sentHubDelete
	outcome hubDeleteOutcome
	err     error // DELETE request error

	// Set by finishHubDelete; printed by the caller in input order.
	lines  []string               // text-mode status lines
	result map[string]interface{} // JSON-mode result entry
	errMsg string                 // non-empty if this agent's delete failed
	done   chan struct{}          // closed once finishHubDelete has run
}

func deleteAgentsViaHub(hubCtx *HubContext, agentNames []string) error {
	PrintUsingHub(hubCtx.Endpoint)

	opts := &hubclient.DeleteAgentOptions{
		DeleteFiles:  true,
		RemoveBranch: !preserveBranch,
		Force:        deleteForce,
	}

	// Send the DELETEs one at a time, in order. Each 202 queues a poll; a
	// feeder starts the queued polls in input order, at most
	// hubDeletePollConcurrency at once, so up to that many slow deletes cost
	// one poll budget in total (n accepted deletes cost at most
	// ceil(n/limit) budgets) instead of one budget each.
	//
	// Local cleanup (git worktree removal, sync state) runs on a single
	// goroutine as each outcome becomes known, so git operations never
	// overlap and a confirmed agent is cleaned up without waiting for slow
	// agents named before it. Each agent's output is buffered and printed
	// in input order, so the results and the JSON are deterministic.
	//
	// There is no SIGINT handler: interrupting the command while polls are
	// still running leaves those agents (whose deletes the Hub may still
	// finish) with their local worktree and sync entry; once the Hub has
	// finished, clean them up with 'scion delete --cleanup-only <name>'.
	// Agents already confirmed by then have been cleaned up, and in text
	// mode each one printed a "Cleaned up locally: <name>" progress line
	// when that happened. Running 'scion delete --cleanup-only' on an agent
	// that was already cleaned up is harmless.
	// A name given twice is deleted once (first occurrence kept). Without
	// this, both DELETEs would be in flight together and the agent could be
	// polled, cleaned up and reported twice.
	agentNames = dedupeNames(agentNames)

	agentSvc := hubCtx.Client.ProjectAgents(hubCtx.ProjectID)
	jobs := make([]*hubDeleteJob, len(agentNames))
	pollQueue := make(chan *hubDeleteJob, len(agentNames))
	finished := make(chan *hubDeleteJob, len(agentNames))

	// Created here, not in the feeder: the feeder may outlive this call
	// when nothing was queued, and must not read package state then.
	sem := make(chan struct{}, max(hubDeletePollConcurrency, 1))
	go func() { // feeder: start polls in input order, bounded
		for job := range pollQueue {
			sem <- struct{}{}
			go func() {
				// The poll has its own budget (hubDeletionWaitOptions); it
				// does not inherit the DELETE request's timeout.
				job.outcome = job.sent.Wait(context.Background())
				<-sem
				finished <- job
			}()
		}
	}()
	go func() { // cleanup: one job at a time, in completion order
		for range agentNames {
			job := <-finished
			finishHubDelete(hubCtx, job)
			close(job.done)
		}
	}()

	for i, agentName := range agentNames {
		statusf("Deleting agent '%s'...\n", agentName)
		job := &hubDeleteJob{name: agentName, done: make(chan struct{})}
		jobs[i] = job

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		// Use project-scoped client which supports agent lookup by name/slug.
		// On 202 the hub is still deleting; the job polls until the outcome
		// is known (design ptone/scion#2483 R4).
		sent, err := sendHubDelete(ctx, agentSvc, agentName, opts)
		cancel()
		job.sent, job.err = sent, err
		if err != nil || !sent.NeedsPoll() {
			if err == nil {
				job.outcome = sent.Wait(context.Background()) // known already; no poll
			}
			finished <- job
			continue
		}
		statusf("Agent '%s': the Hub is still deleting it; waiting for the delete to finish...\n", agentName)
		pollQueue <- job
	}
	close(pollQueue)

	var errs []string
	var results []map[string]interface{}
	for _, job := range jobs {
		<-job.done
		for _, line := range job.lines {
			statusf("%s\n", line)
		}
		if job.result != nil {
			results = append(results, job.result)
		}
		if job.errMsg != "" {
			errs = append(errs, job.errMsg)
		}
	}

	if isJSONOutput() {
		status := "success"
		if len(errs) > 0 {
			status = "partial"
		}
		return outputJSONResult(map[string]interface{}{
			"status":  status,
			"command": "delete",
			"results": results,
		}, len(errs) > 0, "failed to delete some agents via Hub")
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed to delete some agents via Hub:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

// cleanupAfterHubDelete runs the local cleanup for an agent whose delete
// the Hub has confirmed: it removes the agent's local files (worktree,
// agent directory; the git branch too if removeBranch), removes its
// synced-agent entry and advances the sync watermark. Used by scion delete
// and scion stop --rm. The error is from removing the files; the sync state
// is updated either way, since the Hub record is gone. A project with no
// local directory here returns ErrAgentProjectUnresolved as is (see
// cleanupAfterConfirmedHubDelete). An agent with no local files is not an
// error. Calls must not overlap: they run git
// worktree operations.
func cleanupAfterHubDelete(hubCtx *HubContext, agentName string, removeBranch bool) (branchDeleted bool, err error) {
	// A target-hub profile has no local agent files or sync state.
	if hubCtx.profileLocalOnly() {
		return false, nil
	}
	// The Hub dispatches container cleanup to the runtime broker, but local
	// filesystem artifacts must be removed by the CLI to avoid orphaned agents.
	branchDeleted, err = agent.DeleteAgentFiles(agentName, projectPath, removeBranch)
	return branchDeleted, err
}

// cleanupAfterConfirmedHubDelete is cleanupAfterHubDelete for the callers
// that just had the Hub delete the agent (scion delete, scion stop --rm).
// When the project has no local checkout here (for example a hub-native
// project reached with --project from another directory), there is nothing
// local to clean up: that is logged at debug level and is not an error
// (ptone/scion#5083). 'scion delete --cleanup-only' calls
// cleanupAfterHubDelete and reports the missing project instead.
func cleanupAfterConfirmedHubDelete(hubCtx *HubContext, agentName string, removeBranch bool) (bool, error) {
	branchDeleted, err := cleanupAfterHubDelete(hubCtx, agentName, removeBranch)
	if errors.Is(err, agent.ErrAgentProjectUnresolved) {
		util.Debugf("delete: skipping local cleanup for agent %s: %v", agentName, err)
		return false, nil
	}
	return branchDeleted, err
}

// cleanupOnlyCommand is the command that retries an agent's local cleanup
// after the Hub has deleted it. keepBranch adds --preserve-branch, so the
// retry does not delete a git branch the original command kept.
func cleanupOnlyCommand(agentName string, keepBranch bool) string {
	if keepBranch {
		return "scion delete --cleanup-only --preserve-branch " + agentName
	}
	return "scion delete --cleanup-only " + agentName
}

// cleanupOnlyForceHint is appended when --cleanup-only cannot check the Hub.
const cleanupOnlyForceHint = "add --force to remove the local files without checking the Hub"

// deleteAgentsCleanupOnly implements 'scion delete --cleanup-only': for each
// agent it removes only the local files (cleanupAfterHubDelete), after
// checking that the Hub no longer has the agent. hubCtx and hubErr are the
// result of the Hub availability check. The rules:
//   - the Hub still has the agent: refuse (run 'scion delete <agent>');
//   - the Hub has no such agent, or only a soft-deleted one: remove the files;
//   - the Hub cannot be checked (hubErr, including no hub configured, or
//     the lookup fails): refuse unless --force.
//
// --preserve-branch is honoured.
func deleteAgentsCleanupOnly(hubCtx *HubContext, hubErr error, agentNames []string) error {
	agentNames = dedupeNames(agentNames)

	if hubErr != nil {
		reason := fmt.Sprintf("the Hub could not be checked: %v", hubErr)
		if !deleteForce {
			msg := fmt.Sprintf("--cleanup-only checks that the Hub no longer has the agent, but %s\n\nTo %s", reason, cleanupOnlyForceHint)
			return errors.New(msg + ".")
		}
		statusf("Warning: %s; removing local files anyway because of --force.\n", reason)
		hubCtx = nil
	} else {
		PrintUsingHub(hubCtx.Endpoint)
	}

	var errs []string
	var results []map[string]interface{}
	record := func(name, status, msg string) {
		if status == "error" {
			errs = append(errs, fmt.Sprintf("%s: %s", name, msg))
		}
		if isJSONOutput() {
			entry := map[string]interface{}{"agent": name, "status": status}
			if status == "error" {
				entry["error"] = msg
			} else if msg != "" {
				entry["message"] = msg
			}
			results = append(results, entry)
		} else if status != "error" && msg != "" {
			statusln(msg)
		}
	}

	for _, name := range agentNames {
		// cleanupCtx is the hub context the local cleanup gets. It is nil
		// whenever the hub could not be checked for this agent (forced
		// cleanup), so the cleanup is purely local.
		cleanupCtx := hubCtx
		if hubCtx != nil {
			onHub, err := agentStillOnHub(hubCtx, name)
			if err != nil {
				if !deleteForce {
					record(name, "error", fmt.Sprintf("could not check the agent on the Hub: %v; %s", err, cleanupOnlyForceHint))
					continue
				}
				statusf("Warning: could not check agent '%s' on the Hub (%v); removing local files anyway because of --force.\n", name, err)
				cleanupCtx = nil
			} else if onHub {
				record(name, "error", fmt.Sprintf("agent still exists on the Hub; run 'scion delete %s'", name))
				continue
			}
		}

		branchDeleted, err := cleanupAfterHubDelete(cleanupCtx, name, !preserveBranch)
		if err != nil {
			if errors.Is(err, agent.ErrAgentProjectUnresolved) {
				record(name, "error", fmt.Sprintf("no local files to remove: the project has no local directory here (%v)", err))
				continue
			}
			record(name, "error", fmt.Sprintf("local cleanup failed: %v", err))
			continue
		}
		msg := fmt.Sprintf("Removed local files for agent '%s'.", name)
		if branchDeleted {
			msg += fmt.Sprintf(" Git branch associated with agent '%s' deleted.", name)
		}
		record(name, "success", msg)
	}

	if isJSONOutput() {
		status := "success"
		if len(errs) > 0 {
			status = "partial"
		}
		return outputJSONResult(map[string]interface{}{
			"status":  status,
			"command": "delete",
			"results": results,
		}, len(errs) > 0, "failed to clean up some agents")
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to clean up some agents:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

// agentStillOnHub reports whether the Hub still has a live (not
// soft-deleted) agent called name in the project. A 404 means it does not.
func agentStillOnHub(hubCtx *HubContext, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ag, err := hubCtx.Client.ProjectAgents(hubCtx.ProjectID).Get(ctx, name)
	if err != nil {
		if apiclient.IsNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return ag != nil && ag.DeletedAt.IsZero(), nil
}

// dedupeNames returns names without repeats, keeping the first occurrence
// of each and the original order.
func dedupeNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// finishHubDelete turns one agent's DELETE/poll outcome into its result
// and, if the delete is confirmed, removes the local agent files and sync
// entry. It records the result output on job instead of printing it, so the
// caller can print results in input order; only the "Cleaned up locally"
// progress line is printed directly. Calls must not overlap.
func finishHubDelete(hubCtx *HubContext, job *hubDeleteJob) {
	agentName, outcome, err := job.name, job.outcome, job.err
	var jsonExtra map[string]interface{}
	if err != nil {
		if msg, extra, ok := formatLiveDescendantsDeleteError(agentName, err); ok {
			err = errors.New(msg)
			jsonExtra = extra
		} else {
			err = wrapHubError(err)
		}
	} else {
		kept := "local worktree kept"
		if hubCtx.profileLocalOnly() {
			// A target-hub profile has no local worktree.
			kept = "agent kept"
		}
		err = hubDeleteFailure(agentName, outcome, kept)
	}
	if err != nil {
		job.errMsg = fmt.Sprintf("%s: %v", agentName, err)
		if isJSONOutput() {
			entry := map[string]interface{}{
				"agent":  agentName,
				"status": "error",
				"error":  err.Error(),
			}
			for k, v := range jsonExtra {
				entry[k] = v
			}
			job.result = entry
		}
		return
	}

	if !outcome.Confirmed() {
		// Accepted, but completion could not be observed (403 or poll
		// timeout; failures were handled above). Not a failure, but
		// nothing local is touched: the worktree is kept, and the sync
		// state is left alone so that a later sync sees the agent as
		// stale once the hub finishes.
		// A target-hub profile has no local worktree to keep.
		kept := "local worktree kept"
		if hubCtx.profileLocalOnly() {
			kept = ""
		}
		msg := hubDeletePendingMessage(outcome, kept)
		if isJSONOutput() {
			job.result = map[string]interface{}{
				"agent":   agentName,
				"status":  "accepted",
				"message": msg,
			}
			if !hubCtx.profileLocalOnly() {
				job.result["worktreeKept"] = true
			}
		} else {
			job.lines = append(job.lines, fmt.Sprintf("Agent '%s': %s.", agentName, msg))
		}
		return
	}

	// Confirmed (204, or 202 then the poll saw the agent gone).
	// Also clean up local agent files (worktree, agent directory).
	// The Hub dispatches container cleanup to the runtime broker, but local
	// filesystem artifacts must be removed by the CLI to avoid orphaned agents.
	// A target-hub profile has none (ptone/scion#4240).
	if hubCtx.profileLocalOnly() {
		if isJSONOutput() {
			job.result = map[string]interface{}{"agent": agentName, "status": "success"}
		} else {
			job.lines = append(job.lines, fmt.Sprintf("Agent '%s' deleted via Hub.", agentName))
		}
		return
	}
	branchDeleted, err := cleanupAfterConfirmedHubDelete(hubCtx, agentName, !preserveBranch)
	if err != nil {
		job.lines = append(job.lines,
			fmt.Sprintf("Warning: Hub record deleted but local cleanup failed for '%s': %v", agentName, err),
			fmt.Sprintf("Run '%s' to retry targeted cleanup, or 'scion clean' to reset the project.", cleanupOnlyCommand(agentName, preserveBranch)))
	}
	if err == nil {
		// Progress, printed now rather than in input order, so that after
		// an interrupt the user can see which agents need no local cleanup.
		statusf("Cleaned up locally: %s\n", agentName)
	}
	if branchDeleted {
		job.lines = append(job.lines, fmt.Sprintf("Git branch associated with agent '%s' deleted.", agentName))
	}

	if isJSONOutput() {
		job.result = map[string]interface{}{
			"agent":  agentName,
			"status": "success",
		}
	} else {
		job.lines = append(job.lines, fmt.Sprintf("Agent '%s' deleted via Hub.", agentName))
	}
}

func deleteStoppedViaHub(hubCtx *HubContext) error {
	PrintUsingHub(hubCtx.Endpoint)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	agentSvc := hubCtx.Client.ProjectAgents(hubCtx.ProjectID)
	resp, err := agentSvc.List(ctx, &hubclient.ListAgentsOptions{Phase: "stopped"})
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to list agents via Hub: %w", err))
	}

	if len(resp.Agents) == 0 {
		statusln("No stopped agents found.")
		return nil
	}

	var agentNames []string
	for _, a := range resp.Agents {
		agentNames = append(agentNames, a.Name)
	}

	return deleteAgentsViaHub(hubCtx, agentNames)
}

var preserveBranch bool

func init() {
	rootCmd.AddCommand(deleteCmd)
	deleteCmd.Flags().BoolVarP(&preserveBranch, "preserve-branch", "b", false, "Preserve the git branch associated with the worktree")
	deleteCmd.Flags().BoolVar(&deleteStopped, "stopped", false, "Delete all agents with stopped containers")
	deleteCmd.Flags().BoolVar(&deleteCleanupOnly, "cleanup-only", false, "Only remove the agent's local files (worktree, agent directory, branch unless --preserve-branch); refuses while the Hub still has the agent")
	deleteCmd.Flags().BoolVar(&deleteSelf, "self", false, "Allow deleting the current agent when run inside an agent; without it, naming the current agent is refused")
	deleteCmd.Flags().BoolVarP(&deleteForce, "force", "f", false, "Delete from the Hub even if the broker is unreachable, cannot find the agent, or the agent has live descendants; permanent (no soft-delete)")
}

// formatLiveDescendantsDeleteError formats a 409 agent_has_live_descendants
// Hub refusal into a human-readable warning listing each affected live
// descendant and instructing the user how to override with --force.
func formatLiveDescendantsDeleteError(agentName string, err error) (string, map[string]interface{}, bool) {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != apiclient.ErrCodeAgentHasLiveDescendants {
		return "", nil, false
	}

	rawList, _ := apiErr.Details["descendants"].([]interface{})
	truncated, _ := apiErr.Details["truncated"].(bool)

	safeAgentName := safeText(agentName)
	var lines []string
	var structured []map[string]interface{}
	for _, item := range rawList {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		name, _ := m["name"].(string)
		slug, _ := m["slug"].(string)
		phase, _ := m["phase"].(string)

		label := slug
		if label == "" {
			label = name
		}
		if label == "" {
			label = id
		}
		if label == "" {
			continue
		}
		safeLabel := safeText(label)
		safePhase := safeText(phase)
		if safePhase != "" {
			lines = append(lines, fmt.Sprintf("  - %s (%s)", safeLabel, safePhase))
		} else {
			lines = append(lines, fmt.Sprintf("  - %s", safeLabel))
		}
		structured = append(structured, m)
	}

	extra := map[string]interface{}{
		"code": apiclient.ErrCodeAgentHasLiveDescendants,
	}
	if len(structured) > 0 {
		extra["descendants"] = structured
	}
	if truncated {
		extra["truncated"] = true
	}

	if len(lines) == 0 {
		base := safeText(apiErr.Message)
		if base == "" {
			base = fmt.Sprintf("deleting agent '%s' would break the authority chain of live descendant agents", safeAgentName)
		}
		return fmt.Sprintf("%s\nRe-run with 'scion delete --force %s' to delete anyway.", base, safeAgentName), extra, true
	}

	var b strings.Builder
	switch {
	case truncated:
		fmt.Fprintf(&b, "deleting agent '%s' would break the authority chain of at least %d live descendant agents:\n", safeAgentName, len(lines))
	case len(lines) == 1:
		fmt.Fprintf(&b, "deleting agent '%s' would break the authority chain of 1 live descendant agent:\n", safeAgentName)
	default:
		fmt.Fprintf(&b, "deleting agent '%s' would break the authority chain of %d live descendant agents:\n", safeAgentName, len(lines))
	}
	b.WriteString(strings.Join(lines, "\n"))
	if truncated {
		b.WriteString("\n  ... and additional live descendants")
	}
	fmt.Fprintf(&b, "\nDelete the descendant agents first, or re-run with 'scion delete --force %s' to delete anyway.", safeAgentName)
	return b.String(), extra, true
}
