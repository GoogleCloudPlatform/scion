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
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcache"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	listAll        bool
	listDeleted    bool
	listRunning    bool
	listWide       bool
	sortByTime     bool
	filterPhase    string
	filterActivity string
	filterTemplate string
	sortField      string
	sortReverse    bool
	filterLabels   []string
	listCount      int

	// Attribute filters (combine with each other and with
	// --phase/--activity/--template/--label using AND). ptone/scion#2146.
	filterOwner   string
	filterBroker  string
	filterHarness string

	// Relationship filters (mutually exclusive with each
	// other). Empty means unset; scopeInferSentinel (via cobra's
	// NoOptDefVal) means "infer the reference" — see
	// resolveRelationshipReference. ptone/scion#2146.
	filterDescendants string
	filterAncestors   string
	filterLineage     string
)

var validSortFields = map[string]bool{
	"name": true, "phase": true, "created": true, "updated": true, "last-seen": true,
}

// listCmd represents the list command
var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List running scion agents",
	Long: `List scion agents in the current project (or across all projects with --all).

By default, prints a compact table (NAME, TEMPLATE, PHASE, LAST ACTIVITY, LABELS),
adding PROJECT when --all is set (or agents span multiple projects) and DECISIONS
when any listed agent has active decisions. Pass --wide to show all 11 columns.

Use --format tree to display the parent-child creation hierarchy as an indented
tree, or --format tree --json for nested JSON with embedded children arrays.
Combine with --descendants, --ancestors, or --lineage to inspect a sub-tree.`,
	// Args rejects positional arguments so that `scion list --descendants foo`
	// fails loudly instead of silently dropping "foo": --descendants has a
	// NoOptDefVal, so without "=" the flag consumes no value and "foo"
	// parses as a bare positional argument instead of the reference agent.
	// Left unchecked, that positional is simply ignored (listCmd never reads
	// args), so the command would run with --descendants inferring the
	// caller instead of naming "foo" — a silent wrong-answer, not an error.
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return fmt.Errorf(
				"scion list does not take positional arguments (got %v). "+
					"If you meant to name a reference agent for --descendants, --ancestors, or --lineage, "+
					"use \"=\": e.g. --descendants=%s, not --descendants %s",
				args, args[0], args[0])
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateListFlags(); err != nil {
			return err
		}
		// A target-hub profile refuses the flags that need local state
		// or this agent's own identity (ptone/scion#4240).
		if err := checkProfileAgentFlags(cmd); err != nil {
			return err
		}

		// No link prompt here: on the local hub the project is linked
		// automatically, a remote hub asks in EnsureHubReady, and a
		// target-hub profile never links a local project.
		hubCtx, err := requireHub(projectPath)
		if err != nil {
			return err
		}

		return listAgentsViaHub(hubCtx)
	},
}

// listAgentsViaHub lists agents using the Hub API
func listAgentsViaHub(hubCtx *HubContext) error {
	PrintUsingHub(hubCtx.Endpoint)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	parsedLabels, err := parseLabels(filterLabels)
	if err != nil {
		return asUsageError(err)
	}

	opts := &hubclient.ListAgentsOptions{
		IncludeDeleted:      listDeleted,
		Phase:               filterPhase,
		Labels:              parsedLabels,
		IncludeAuthority:    cliShowsAgentAuthority(resolveMode()),
		IncludeCapabilities: isJSONOutput(),
		IncludeDecisions:    true,
	}
	if listCount > 0 {
		opts.Page.Limit = listCount
	}
	agentSvc := hubCtx.Client.Agents()

	if !listAll {
		// Get the project ID for the current project
		projectID, err := GetProjectID(hubCtx)
		if err != nil {
			return wrapHubError(err)
		}
		opts.ProjectID = projectID
		agentSvc = hubCtx.Client.ProjectAgents(projectID)
	}
	// This check only applies under --all: the project-scoped branch above
	// already handles !listAll, and a project-scoped agent token has its
	// own same-project carve-out (listProjectAgents,
	// pkg/hub/handlers_projects_core.go).
	if listAll && hubCtx.CredentialKind == hubsync.CredentialKindAgentToken && (filterDescendants != "" || filterAncestors != "" || filterLineage != "") {
		// A bare agent token has no hub-wide list authority: the global
		// endpoint --all drives the final listing through returns nothing
		// for it, which would otherwise look like a wrong, silently empty
		// list indistinguishable from "no descendants" (ptone/scion#2146).
		//
		// Keys on hubCtx.CredentialKind — the credential
		// hubsync.createHubClient actually selected, not CLI mode — so a
		// user-authenticated caller (OAuth, or dev auth on a localhost hub)
		// running inside an agent container is not blocked. This does not
		// catch an agent token that carries a group-derived agent.list
		// grant; "drop --all" is still the correct remedy in that case too.
		return fmt.Errorf("--all cannot be combined with --descendants/--ancestors/--lineage when authenticated with an agent token: " +
			"an agent token can only list agents in its own project; drop --all")
	}

	if filterOwner != "" {
		ownerID, err := resolveOwnerID(ctx, hubCtx.Client, filterOwner)
		if err != nil {
			return wrapHubError(err)
		}
		opts.OwnerID = ownerID
	}

	if filterBroker != "" {
		broker, err := resolveBrokerByNameOrID(ctx, hubCtx.Client, filterBroker)
		if err != nil {
			return wrapHubError(err)
		}
		opts.RuntimeBrokerID = broker.ID
	}

	if filterHarness != "" {
		opts.HarnessConfig = filterHarness
	}

	// Relationship flags. Mutually exclusive with each other — enforced by
	// cobra's MarkFlagsMutuallyExclusive at parse time (see init below) — so
	// at most one of these is non-empty here.
	switch {
	case filterDescendants != "":
		agentRef, userID, err := resolveRelationshipReference(ctx, hubCtx.Client, filterDescendants)
		if err != nil {
			return err
		}
		if userID != "" {
			// A user reference: Ancestry records the creator user directly
			// (see createAgent/handlers_agents_core.go and
			// createProjectAgent/handlers_projects_core.go, the two
			// handlers that build it), so the same AncestorID predicate
			// that works for an agent reference works unchanged here.
			opts.AncestorID = userID
		} else {
			refAgent, err := resolveReferenceAgent(ctx, agentSvc, agentRef)
			if err != nil {
				return wrapHubError(err)
			}
			opts.AncestorID = refAgent.ID
		}

	case filterAncestors != "":
		agentRef, userID, err := resolveRelationshipReference(ctx, hubCtx.Client, filterAncestors)
		if err != nil {
			return err
		}
		if userID != "" {
			// A user has no Ancestry chain of its own — nothing to list.
			return displayAgents(nil, listAll)
		}
		refAgent, err := resolveReferenceAgent(ctx, agentSvc, agentRef)
		if err != nil {
			return wrapHubError(err)
		}
		if len(refAgent.Ancestry) == 0 {
			// Ancestry is empty (a legacy agent with no recorded lineage —
			// production ancestry is always [creatorUser, ...ancestor
			// agents..., parent] and never empty for a normally-created
			// agent; even a root, user-created agent has Ancestry=[userID]).
			// Short-circuit locally rather than sending an empty id-list
			// query: an id query with zero "id" params is indistinguishable
			// on the wire from "no id restriction at all", which would
			// silently widen the result to every authorized agent instead
			// of none.
			return displayAgents(nil, listAll)
		}
		opts.IDs = refAgent.Ancestry

	case filterLineage != "":
		agentRef, userID, err := resolveRelationshipReference(ctx, hubCtx.Client, filterLineage)
		if err != nil {
			return err
		}
		if userID != "" {
			// A user has no Ancestry (no parent to walk to) and no single
			// project of its own — a user reference roots at itself and is
			// intentionally NOT project-bounded, same as --descendants for
			// that user: every agent the user has created, at any depth,
			// across every project the caller can see (--all) or the
			// current project (default).
			opts.LineageRootID, err = resolveLineageRootID(ctx, agentSvc, userID, nil)
			if err != nil {
				return wrapHubError(err)
			}
		} else {
			refAgent, err := resolveReferenceAgent(ctx, agentSvc, agentRef)
			if err != nil {
				return wrapHubError(err)
			}
			opts.LineageRootID, err = resolveLineageRootID(ctx, agentSvc, refAgent.ID, refAgent.Ancestry)
			if err != nil {
				return wrapHubError(err)
			}
			// Project-bound the query to the reference's own project,
			// matching cascadeMessageMode's scoping (ptone/scion#2146) — a
			// creation-tree neighborhood does not cross project boundaries.
			// Without --all this is already implied by
			// opts.ProjectID (set above); under --all it is the only thing
			// that keeps --lineage from searching every project.
			opts.ProjectID = refAgent.ProjectID
		}
	}

	resp, err := agentSvc.List(ctx, opts)
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to list agents via Hub: %w", err))
	}

	// Warn on stderr when results are truncated
	if resp.Page.TotalCount > len(resp.Agents) {
		fmt.Fprintf(os.Stderr, "Warning: showing %d of %d agents. Use --count %d to see all.\n",
			len(resp.Agents), resp.Page.TotalCount, resp.Page.TotalCount)
	}

	// Convert Hub agents to local AgentInfo format
	agents := make([]api.AgentInfo, len(resp.Agents))
	for i, a := range resp.Agents {
		agents[i] = hubAgentToAgentInfo(a)
	}

	// Update agent name cache for completion. A target-hub profile writes
	// no local state, so its listing does not update the cache.
	if !hubCtx.profileLocalOnly() {
		updateAgentNameCache(resp.Agents)
	}

	// Client-side enrichment: fetch broker/project names if not provided by Hub
	enrichAgentsClientSide(ctx, hubCtx.Client, agents)

	// The table has no identity column, so only JSON output pays for the
	// service account lookups that supply display names.
	if isJSONOutput() {
		fillGCPIdentityDisplayNames(ctx, hubCtx.Client, agents)
	}

	return displayAgents(agents, listAll)
}

// resolveOwnerID resolves --owner's value — a user's display name, email,
// Hub ID, or the literal "me" — to a Hub user ID. It follows the same
// ID-first-then-name-search convention as resolveBrokerByNameOrID (broker.go)
// so the three name-resolving flags (--owner, --broker, and agent-name
// resolution for the relationship flags) behave consistently.
func resolveOwnerID(ctx context.Context, client hubclient.Client, ownerRef string) (string, error) {
	ownerRef = strings.TrimSpace(ownerRef)

	if ownerRef == "me" {
		self, err := client.Auth().Me(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to resolve --owner me: %w", err)
		}
		return self.ID, nil
	}

	// Try as a direct user ID first.
	if user, err := client.Users().Get(ctx, ownerRef); err == nil {
		return user.ID, nil
	} else if apiclient.IsForbiddenError(err) {
		if _, uerr := uuid.Parse(ownerRef); uerr == nil {
			return ownerRef, nil
		}
		if resolveMode() == ModeAgent {
			return "", fmt.Errorf("--owner %q: owner lookup by email or name is not available to agents; use the user ID or --owner me", ownerRef)
		}
		return "", fmt.Errorf("failed to resolve --owner %q: %w", ownerRef, err)
	} else if !apiclient.IsNotFoundError(err) {
		return "", fmt.Errorf("failed to resolve --owner %q: %w", ownerRef, err)
	}

	// Fall back to a name/email search, paging through every result rather
	// than only the first page. Search is a substring match, so an exact
	// match can easily be pushed past the first page by other users sharing
	// the same substring (ptone/scion#2146).
	lower := strings.ToLower(ownerRef)
	var matches []hubclient.User
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxResolutionPages {
			return "", fmt.Errorf("--owner %q: too many matching users to search exhaustively; use the user ID instead", ownerRef)
		}
		resp, err := client.Users().List(ctx, &hubclient.ListUsersOptions{
			Search: ownerRef,
			Page:   apiclient.PageOptions{Cursor: cursor},
		})
		if err != nil {
			if apiclient.IsForbiddenError(err) && resolveMode() == ModeAgent {
				return "", fmt.Errorf("--owner %q: owner lookup by email or name is not available to agents; use the user ID or --owner me", ownerRef)
			}
			return "", fmt.Errorf("failed to search for user %q: %w", ownerRef, err)
		}
		for _, u := range resp.Users {
			if strings.ToLower(u.Email) == lower || strings.ToLower(u.DisplayName) == lower {
				matches = append(matches, u)
			}
		}
		if resp.Page.NextCursor == "" {
			break
		}
		cursor = resp.Page.NextCursor
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("--owner %q: no matching user found", ownerRef)
	case 1:
		return matches[0].ID, nil
	default:
		return "", fmt.Errorf("--owner %q matches multiple users - use the user ID instead", ownerRef)
	}
}

// resolveRelationshipReference interprets a relationship flag's raw value.
// scopeInferSentinel is what cobra's NoOptDefVal substitutes when the flag is
// given with no explicit value (bare `--descendants`, as opposed to
// `--descendants=foo`) — see init() below.
//
// An explicit non-sentinel value always names an agent (by ID, slug, or
// name) and is returned as agentRef unchanged, in every CLI mode.
//
// A bare flag infers the reference (ptone/scion#2146 Q2):
//   - Agent mode: the calling agent, via SCION_AGENT_ID (the same env var
//     `scion whoami` treats as canonical) — returned as agentRef.
//   - Human mode: the calling user, resolved via the Hub's
//     current-session identity (`client.Auth().Me()`) — returned as userID.
//     There is no error case for "no calling principal" here: outside an
//     agent container the CLI is always driven by some authenticated user.
//
// Exactly one of agentRef/userID is non-empty on a nil error.
func resolveRelationshipReference(ctx context.Context, client hubclient.Client, flagValue string) (agentRef, userID string, err error) {
	if flagValue != scopeInferSentinel {
		return flagValue, "", nil
	}
	if resolveMode() == ModeAgent {
		id := os.Getenv("SCION_AGENT_ID")
		if id == "" {
			return "", "", fmt.Errorf("SCION_AGENT_ID is not set; cannot determine the calling agent")
		}
		return id, "", nil
	}
	self, err := client.Auth().Me(ctx)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve the calling user: %w", err)
	}
	return "", self.ID, nil
}

// resolveLineageRootID computes the --lineage root under the decided
// semantics (ptone/scion#2146, option (i) — a creation-tree neighborhood,
// NOT a messaging-permission query; see the flag help and cli.md, and
// store.AgentFilter.LineageRootID's doc for what the resulting predicate
// actually computes):
//
//   - Ancestry is empty: covers a user reference directly (a user never has
//     Ancestry) and a legacy, pre-ancestry-tracking agent. Root at self —
//     there is no parent to walk to.
//   - Ancestry has exactly one entry: that entry is EITHER the creating
//     user's ID (the common, top-level-agent case) OR another agent's ID.
//     The latter is real, not hypothetical: `createAgent`
//     (`handlers_agents_core.go`) and `createProjectAgent`
//     (`handlers_projects_core.go`) each set a child's Ancestry to
//     `creatorAgent.Ancestry + [creatorAgent.ID]` when the creator resolved
//     to an agent — so if that creator's OWN Ancestry was itself empty (its
//     `GetAgent` lookup failed at creation time, it was created by an
//     identity that is neither a user nor an agent, or it predates ancestry
//     tracking entirely), the child's Ancestry is `[creatorAgent.ID]`:
//     length 1, but an AGENT's ID, not a user's (ptone/scion#2146).
//     `len(ancestry)` alone cannot distinguish the two; only resolving what
//     the ID actually names can. So it is resolved through the same
//     authorized-list mechanism `resolveReferenceAgent` uses — never a bare
//     per-ID fetch outside list authorization (see
//     `isAncestryEntryAnAgent`) — and roots at that agent if found, or at
//     the reference itself otherwise (a user, or an agent the caller
//     cannot see — both must be indistinguishable to the caller, so both
//     root at self).
//   - Ancestry has two or more entries: the last entry is always the direct
//     parent AGENT's ID by construction — `createAgent`/`createProjectAgent`
//     only ever append when the creator resolved to an agent, so at this
//     length the appended, last entry is unconditionally that creator
//     agent's own ID,
//     never a user's (a user can only ever appear as Ancestry[0], the
//     original creator at the base of the chain, never later). No lookup
//     is needed at this length. (This is the same definition
//     `isDirectParentChild` uses in `pkg/hub/authorize_message.go` for
//     branch-mode messaging — reused here only as "the direct creator",
//     not for any messaging implication.)
//
// Only the length-1 case needs a network call, and that call resolves
// through the caller's own authorized list (the same choke point the final
// narrowing query uses), so it can never confirm an unauthorized ID is an
// agent, let alone use it as a lineage root undetected. Whatever ID this
// function returns is handed to store.AgentFilter.LineageRootID (via
// ListAgentsOptions.LineageRootID), which is itself ANDed with the caller's
// authorized scope, so an unauthorized or nonexistent root simply yields no
// matches rather than an error or a disclosure.
func resolveLineageRootID(ctx context.Context, agentSvc hubclient.AgentService, id string, ancestry []string) (string, error) {
	switch len(ancestry) {
	case 0:
		return id, nil
	case 1:
		parent, isAgent, err := isAncestryEntryAnAgent(ctx, agentSvc, ancestry[0])
		if err != nil {
			return "", err
		}
		if !isAgent {
			return id, nil
		}
		return parent.ID, nil
	default:
		return ancestry[len(ancestry)-1], nil
	}
}

// isAncestryEntryAnAgent resolves ancestryEntry — a literal principal ID
// taken from an Ancestry array, always a UUID, never a name or slug — to an
// agent via the same authorized-list IDs-narrowing mechanism
// resolveReferenceAgent uses (ptone/scion#2146), rather than a bare per-ID
// GET that would risk confirming an unauthorized ID is an agent.
// It returns (agent, true, nil) when ancestryEntry names a visible agent,
// and (nil, false, nil) — not an error — when it does not: almost always
// because it is a user's ID (the common case), but also an agent the caller
// is not authorized to see, which must be treated identically (never
// distinguished from "it's a user" by the caller). A non-nil error is
// reserved for a genuine resolution failure (e.g. a network error), never
// for a plain not-found/zero-result outcome.
func isAncestryEntryAnAgent(ctx context.Context, agentSvc hubclient.AgentService, ancestryEntry string) (match *hubclient.Agent, isAgent bool, err error) {
	resp, err := agentSvc.List(ctx, &hubclient.ListAgentsOptions{IDs: []string{ancestryEntry}})
	if err != nil {
		return nil, false, fmt.Errorf("failed to resolve ancestry entry %q: %w", ancestryEntry, err)
	}
	// Only trust a result whose ID actually equals ancestryEntry, mirroring
	// resolveReferenceAgent's own skepticism of the response shape — a Hub
	// that predates ptone/scion#2146 and silently ignores the `id` query
	// param would otherwise hand back an arbitrary agent, which this
	// authz-adjacent path (its result becomes the --lineage root) must never
	// trust blindly.
	var found *hubclient.Agent
	for i := range resp.Agents {
		if resp.Agents[i].ID == ancestryEntry {
			if found != nil {
				// IDs is a single-element set; the server should never
				// return more than one exact-ID match. Fail loud rather
				// than guess which one, same as resolveReferenceAgent.
				return nil, false, fmt.Errorf("ancestry entry %q unexpectedly matched more than one record", ancestryEntry)
			}
			found = &resp.Agents[i]
		}
	}
	if found == nil {
		return nil, false, nil
	}
	return found, true, nil
}

// maxResolutionPages bounds how many pages resolveOwnerID and
// resolveReferenceAgent will fetch while searching for an exact name/email
// match, so a misbehaving or never-terminating cursor cannot hang the CLI
// forever (ptone/scion#2146).
const maxResolutionPages = 1000

// resolveReferenceAgent resolves ref (an agent ID, slug, or name) to the full
// agent record. It resolves through agentSvc's authorized *list* — the same
// choke point the final narrowing query uses — rather than treating a
// single-resource GET as authoritative.
//
// GET is tried first as a fast, cheap path that is correct whenever it
// succeeds (notably when ref is the caller's own ID). But many agent
// identities are denied GET on any agent other than themselves with a plain
// 403, even though the identical agent is visible through the list endpoint
// (ptone/scion#2146) — using GET as the primary path silently failed
// --descendants=<peer> and --ancestors=<peer> for exactly the
// audience (agents naming a sibling) these flags exist for. So both 404 and
// 403 fall through to list-based resolution below, never just 404.
func resolveReferenceAgent(ctx context.Context, agentSvc hubclient.AgentService, ref string) (*hubclient.Agent, error) {
	if a, err := agentSvc.Get(ctx, ref); err == nil {
		return a, nil
	} else if !apiclient.IsNotFoundError(err) && !apiclient.IsForbiddenError(err) {
		return nil, fmt.Errorf("failed to resolve agent %q: %w", ref, err)
	}

	// If ref looks like an agent ID, ask the list endpoint to narrow
	// directly to it — the same IDs mechanism --ancestors already uses —
	// instead of paging through every agent for what is usually the common
	// case.
	if _, err := uuid.Parse(ref); err == nil {
		resp, err := agentSvc.List(ctx, &hubclient.ListAgentsOptions{IDs: []string{ref}})
		if err != nil {
			return nil, fmt.Errorf("failed to resolve agent %q: %w", ref, err)
		}
		// Only trust a result whose ID actually equals ref (ptone/scion#2146,
		// mirroring isAncestryEntryAnAgent's own hardening in the other
		// direction): a Hub that predates this change and silently ignores
		// the `id` query param would otherwise hand back an arbitrary agent
		// — in a project with
		// exactly one visible agent, that agent, for ANY UUID reference.
		// The final list query is still authz-bounded regardless, so this
		// is a correctness fix, not a leak fix.
		var match *hubclient.Agent
		for i := range resp.Agents {
			if resp.Agents[i].ID == ref {
				if match != nil {
					return nil, fmt.Errorf("agent %q unexpectedly matched more than one record", ref)
				}
				match = &resp.Agents[i]
			}
		}
		if match == nil {
			return nil, fmt.Errorf("agent %q not found", ref)
		}
		return match, nil
	}

	// Not a UUID: page through the full authorized list, matching by slug or
	// name, until an exact match is found or the list is exhausted
	// (ptone/scion#2146 — matching only the first page silently missed real
	// agents on a large, `--all`-scoped hub).
	var matches []hubclient.Agent
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxResolutionPages {
			return nil, fmt.Errorf("agent %q: too many agents to search exhaustively; use the agent ID instead", ref)
		}
		resp, err := agentSvc.List(ctx, &hubclient.ListAgentsOptions{Page: apiclient.PageOptions{Cursor: cursor}})
		if err != nil {
			return nil, fmt.Errorf("failed to look up agent %q: %w", ref, err)
		}
		for i := range resp.Agents {
			a := resp.Agents[i]
			if a.Slug == ref || a.Name == ref {
				matches = append(matches, a)
			}
		}
		if resp.Page.NextCursor == "" {
			break
		}
		cursor = resp.Page.NextCursor
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("agent %q not found", ref)
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("agent %q matches multiple agents - use the agent ID instead", ref)
	}
}

// enrichAgentsClientSide populates project and RuntimeBrokerName fields client-side
// when the Hub doesn't provide them (for backwards compatibility with older Hubs).
func enrichAgentsClientSide(ctx context.Context, client hubclient.Client, agents []api.AgentInfo) {
	// Collect unique IDs that need enrichment
	brokerIDs := make(map[string]struct{})
	projectIDs := make(map[string]struct{})
	for _, a := range agents {
		if a.RuntimeBrokerName == "" && a.RuntimeBrokerID != "" {
			brokerIDs[a.RuntimeBrokerID] = struct{}{}
		}
		if a.Project == "" && a.ProjectID != "" {
			projectIDs[a.ProjectID] = struct{}{}
		}
	}

	// Fetch broker names
	brokerNames := make(map[string]string)
	for id := range brokerIDs {
		if broker, err := client.RuntimeBrokers().Get(ctx, id); err == nil {
			brokerNames[id] = broker.Name
		}
	}

	// Fetch project names
	projectNames := make(map[string]string)
	for id := range projectIDs {
		if project, err := client.Projects().Get(ctx, id); err == nil {
			projectNames[id] = project.Name
		}
	}

	// Apply enrichment
	for i := range agents {
		if agents[i].RuntimeBrokerName == "" {
			if name, ok := brokerNames[agents[i].RuntimeBrokerID]; ok {
				agents[i].RuntimeBrokerName = name
			}
		}
		if agents[i].Project == "" {
			if name, ok := projectNames[agents[i].ProjectID]; ok {
				agents[i].Project = name
			}
		}
	}
}

// hubAgentToAgentInfo converts a Hub API Agent to a local AgentInfo
func hubAgentToAgentInfo(a hubclient.Agent) api.AgentInfo {
	// Map to Phase/Activity for api.AgentInfo.
	// Prefer structured Phase/Activity fields; fall back to legacy Status field.
	phase, activity := hubAgentPhaseActivity(a.Phase, a.Activity, a.Status)

	// Prefer slug for display name to ensure consistent case-insensitive naming
	displayName := a.Slug
	if displayName == "" {
		displayName = a.Name
	}
	info := api.AgentInfo{
		ID:                  a.ID,
		Slug:                a.Slug,
		ContainerID:         a.ContainerID,
		Name:                displayName,
		Template:            a.Template,
		HarnessConfig:       a.HarnessConfig,
		HarnessAuth:         a.HarnessAuth,
		Project:             a.Project,
		ProjectID:           a.ProjectID,
		Labels:              a.Labels,
		Annotations:         a.Annotations,
		Phase:               phase,
		Activity:            activity,
		ContainerStatus:     a.ContainerStatus,
		Image:               a.Image,
		ReportedRuntime:     a.ReportedRuntime,
		ReportedImageDigest: a.ReportedImageDigest,
		StartupWarnings:     a.StartupWarnings,
		Generation:          a.Generation,
		LastReincarnatedAt:  a.LastReincarnatedAt,
		Detached:            a.Detached,
		Runtime:             a.Runtime,
		RuntimeBrokerID:     a.RuntimeBrokerID,
		RuntimeBrokerName:   a.RuntimeBrokerName,
		RuntimeBrokerType:   a.RuntimeBrokerType,
		RuntimeState:        a.RuntimeState,
		WebPTYEnabled:       a.WebPTYEnabled,
		TaskSummary:         a.TaskSummary,
		Created:             a.Created,
		Updated:             a.Updated,
		LastSeen:            a.LastSeen,
		LastActivityEvent:   a.LastActivityEvent,
		DeletedAt:           a.DeletedAt,
		CreatedBy:           a.CreatedBy,
		OwnerID:             a.OwnerID,
		Ancestry:            a.Ancestry,
		StateVersion:        a.StateVersion,
		ProvisionedOnly:     a.ProvisionedOnly,
		ExitCode:            a.ExitCode,
		ExitReason:          a.ExitReason,
		SuspendReason:       a.SuspendReason,
		SuspendPolicy:       a.SuspendPolicy,
		Authority:           a.Authority,
		Decisions:           a.Decisions,
		ResolvedHarness:     a.ResolvedHarness,
		HarnessCapabilities: a.HarnessCapabilities,
		Launch:              a.Launch,

		StalledFromActivity: a.StalledFromActivity,
	}
	if a.StallReason != nil {
		info.StallReason = *a.StallReason
	}
	if a.Deletion != nil {
		info.DeletionState = a.Deletion.State
		info.DeletionCode = a.Deletion.Code
		info.DeletionError = a.Deletion.Error
	}
	if a.Message != "" {
		info.Detail = &api.AgentDetail{Message: a.Message}
	}

	// Populate provenance and config fields from AppliedConfig when present
	// (including fallbacks for older Hubs that don't enrich top-level fields).
	if a.AppliedConfig != nil {
		if info.Harness == "" && a.AppliedConfig.Harness != "" {
			info.Harness = a.AppliedConfig.Harness
		}
		if info.Model == "" && a.AppliedConfig.Model != "" {
			info.Model = a.AppliedConfig.Model
		}
		if info.Image == "" && a.AppliedConfig.Image != "" {
			info.Image = a.AppliedConfig.Image
		}
		if info.HarnessConfig == "" && a.AppliedConfig.HarnessConfig != "" {
			info.HarnessConfig = a.AppliedConfig.HarnessConfig
		}
		if info.HarnessAuth == "" && a.AppliedConfig.HarnessAuth != "" {
			info.HarnessAuth = a.AppliedConfig.HarnessAuth
		}
		if info.Profile == "" && a.AppliedConfig.Profile != "" {
			info.Profile = a.AppliedConfig.Profile
		}
		if info.TemplateContentHash == "" && a.AppliedConfig.TemplateHash != "" {
			info.TemplateContentHash = a.AppliedConfig.TemplateHash
		}
		if info.HarnessConfigContentHash == "" && a.AppliedConfig.HarnessConfigHash != "" {
			info.HarnessConfigContentHash = a.AppliedConfig.HarnessConfigHash
		}
	}
	if info.Harness == "" && a.ResolvedHarness != "" {
		info.Harness = a.ResolvedHarness
	}

	info.GCPIdentity = agentGCPIdentity(a)

	// Convert Kubernetes info if present
	if a.Kubernetes != nil {
		info.Kubernetes = &api.AgentK8sMetadata{
			Cluster:   a.Kubernetes.Cluster,
			Namespace: a.Kubernetes.Namespace,
			PodName:   a.Kubernetes.PodName,
			SyncedAt:  a.Kubernetes.SyncedAt,
		}
	}

	return info
}

// filterRunningAgents returns only agents whose phase is not stopped, error
// or halted.
func filterRunningAgents(agents []api.AgentInfo) []api.AgentInfo {
	filtered := make([]api.AgentInfo, 0, len(agents))
	for _, a := range agents {
		p := state.Phase(a.Phase)
		if p == state.PhaseStopped || p == state.PhaseError || p == state.PhaseHalted {
			continue
		}
		filtered = append(filtered, a)
	}
	return filtered
}

// exitReasonPhaseLabel shows a halted or errored agent's exit reason next
// to its phase, using the reason's fixed display label. A halted agent
// always shows one, e.g. "halted (preempted)" ("unknown" when none is
// recorded). An agent in phase error shows it, e.g. "error (crashed)",
// only when one is recorded: an init failure (failed clone or pre-start)
// has none, and its reason is in the message. Any other phase is returned
// unchanged.
func exitReasonPhaseLabel(phase, exitReason string) string {
	switch {
	case phase == string(state.PhaseHalted):
		return phase + " (" + state.ExitReason(exitReason).Label() + ")"
	case phase == string(state.PhaseError) && exitReason != "":
		return phase + " (" + state.ExitReason(exitReason).Label() + ")"
	}
	return phase
}

// suspendedPhaseLabel shows why a suspended agent was suspended next to its
// phase, e.g. "suspended (idle)" or "suspended · completed (idle)", when a
// known reason is recorded; any other phase, or no or an unknown reason, is
// returned unchanged.
func suspendedPhaseLabel(phase, reason string) string {
	r := state.SuspendReason(reason)
	isSuspended := phase == string(state.PhaseSuspended) ||
		strings.HasPrefix(phase, string(state.PhaseSuspended)+" · ")
	if isSuspended && r != "" && r.IsValid() {
		return phase + " (" + reason + ")"
	}
	return phase
}

// neverSuspendPhaseLabel appends the never-suspend marker to the phase column
// when the agent has suspend_policy=never.
func neverSuspendPhaseLabel(phase, suspendPolicy string) string {
	if suspendPolicy == "never" {
		return phase + " ⏻"
	}
	return phase
}

// deletionPhaseLabel annotates the phase column when a Hub deletion custody
// hold is active on the agent (Tokenomics P6.2, ptone/scion#9254).
func deletionPhaseLabel(phase, deletionState, deletionCode string) string {
	if deletionState != hubclient.DeletionStateHeld {
		return phase
	}
	if deletionCode != "" {
		return phase + " [delete held: " + deletionCode + "]"
	}
	return phase + " [delete held]"
}

// validateListFlags checks that filter and sort flag values are valid.
func validateListFlags() error {
	if listCount < 0 {
		return newUsageError("invalid --count value %d: must be non-negative", listCount)
	}
	if filterPhase != "" {
		filterPhase = strings.ToLower(filterPhase)
		if !state.Phase(filterPhase).IsValid() {
			valid := make([]string, 0, len(state.Phases()))
			for _, p := range state.Phases() {
				valid = append(valid, string(p))
			}
			return newUsageError("invalid phase %q; valid values: %s", filterPhase, strings.Join(valid, ", "))
		}
	}
	if filterActivity != "" {
		filterActivity = strings.ToLower(filterActivity)
		if !state.Activity(filterActivity).IsValid() {
			valid := make([]string, 0, len(state.Activities()))
			for _, a := range state.Activities() {
				valid = append(valid, string(a))
			}
			return newUsageError("invalid activity %q; valid values: %s", filterActivity, strings.Join(valid, ", "))
		}
	}
	if sortField != "" {
		sortField = strings.ToLower(sortField)
		if !validSortFields[sortField] {
			valid := make([]string, 0, len(validSortFields))
			for k := range validSortFields {
				valid = append(valid, k)
			}
			sort.Strings(valid)
			return newUsageError("invalid sort field %q; valid values: %s", sortField, strings.Join(valid, ", "))
		}
	}
	return nil
}

// filterAgentsByFlags applies --phase, --activity, and --template filters.
func filterAgentsByFlags(agents []api.AgentInfo) []api.AgentInfo {
	if filterPhase == "" && filterActivity == "" && filterTemplate == "" {
		return agents
	}
	filtered := make([]api.AgentInfo, 0, len(agents))
	for _, a := range agents {
		if filterPhase != "" && !strings.EqualFold(a.Phase, filterPhase) {
			continue
		}
		if filterActivity != "" {
			if !strings.EqualFold(a.Activity, filterActivity) {
				continue
			}
			// Without an explicit --phase, --activity selects active/terminal
			// agents rather than suspended rows carrying a retained activity.
			if filterPhase == "" && strings.EqualFold(a.Phase, string(state.PhaseSuspended)) {
				continue
			}
		}
		if filterTemplate != "" && !strings.EqualFold(a.Template, filterTemplate) {
			continue
		}
		filtered = append(filtered, a)
	}
	return filtered
}

// sortAgentsByField sorts agents by the --sort field.
func sortAgentsByField(agents []api.AgentInfo) {
	if sortField == "" {
		return
	}
	sort.SliceStable(agents, func(i, j int) bool {
		var less bool
		switch sortField {
		case "name":
			less = strings.ToLower(agents[i].Name) < strings.ToLower(agents[j].Name)
		case "phase":
			less = agents[i].Phase < agents[j].Phase
		case "created":
			less = agents[i].Created.Before(agents[j].Created)
		case "updated":
			less = agents[i].Updated.Before(agents[j].Updated)
		case "last-seen":
			ti := agents[i].LastActivityEvent
			if ti.IsZero() {
				ti = agents[i].LastSeen
			}
			tj := agents[j].LastActivityEvent
			if tj.IsZero() {
				tj = agents[j].LastSeen
			}
			less = ti.Before(tj)
		default:
			return false
		}
		// Timestamps default to descending (newest first); name/phase default to ascending
		descByDefault := sortField == "created" || sortField == "updated" || sortField == "last-seen"
		if descByDefault != sortReverse {
			return !less
		}
		return less
	})
}

// agentListRow holds formatted display columns shared between table and tree
// views of scion list.
type agentListRow struct {
	phase           string
	containerStatus string
	harnessConfig   string
	lastActivity    string
	broker          string
	decisions       string
	labels          string
}

// formatAgentListRow computes the display strings for a single agent row so
// table and tree views stay in sync on phase annotations, activity, and labels.
func formatAgentListRow(a api.AgentInfo) agentListRow {
	phase := a.Phase
	if phase == "" {
		phase = "unknown"
	}
	if phase == string(state.PhaseStopped) && state.Activity(a.Activity).IsTerminal() {
		phase = a.Activity
	} else if phase == string(state.PhaseSuspended) && state.Activity(a.Activity).IsRetainedOnSuspend() {
		phase = phase + " · " + state.Activity(a.Activity).DisplayLabel()
	}
	phase = exitReasonPhaseLabel(phase, a.ExitReason)
	phase = suspendedPhaseLabel(phase, a.SuspendReason)
	phase = provisionedPhaseLabel(phase, a.ProvisionedOnly)
	phase = authorityPhaseLabel(phase, a.Authority)
	phase = neverSuspendPhaseLabel(phase, a.SuspendPolicy)
	phase = deletionPhaseLabel(phase, a.DeletionState, a.DeletionCode)

	containerStatus := a.ContainerStatus
	if containerStatus == "created" && a.ID == "" {
		containerStatus = "none"
	}
	harnessConfig := a.HarnessConfig
	if harnessConfig == "" {
		harnessConfig = "-"
	}
	activityTime := agentActivityTime(a)
	displayAgent := a
	if a.Phase == string(state.PhaseSuspended) && !state.Activity(a.Activity).IsRetainedOnSuspend() {
		displayAgent.Activity = ""
	}
	lastActivity := formatAgentLastActivity(displayAgent, activityTime)

	// Use broker name if available, otherwise fall back to ID
	broker := a.RuntimeBrokerName
	if broker == "" {
		broker = a.RuntimeBrokerID
	}

	return agentListRow{
		phase:           phase,
		containerStatus: containerStatus,
		harnessConfig:   harnessConfig,
		lastActivity:    lastActivity,
		broker:          broker,
		decisions:       formatAgentDecisions(a.Decisions),
		labels:          formatListLabels(a.Labels),
	}
}

// displayAgents displays agents in the requested format.
func displayAgents(agents []api.AgentInfo, all bool) error {
	if listRunning {
		agents = filterRunningAgents(agents)
	}

	// Resolve human-friendly template names from raw values that may
	// contain cache paths or remote URIs (mirrors the 813307c fix for
	// the tmux footer).
	for i := range agents {
		agents[i].Template = config.FriendlyTemplateName(agents[i].Template)
	}

	// Apply --phase, --activity, --template filters
	agents = filterAgentsByFlags(agents)

	if outputFormat == "tree" {
		if isJSONOutput() {
			roots := buildAgentForest(agents, listTreeComparator())
			return writeJSONTo(os.Stdout, roots)
		}
		if len(agents) == 0 {
			if all {
				fmt.Println("No active agents found across any projects.")
			} else {
				fmt.Println("No active agents found in the current project.")
			}
			return nil
		}
		roots := buildAgentForest(agents, listTreeComparator())
		if err := renderAgentTree(os.Stdout, roots, all); err != nil {
			return err
		}
		if hint := provisionedOnlyListHint(agents, all); hint != "" {
			// stderr, so scripts that parse the output on stdout are unaffected.
			fmt.Fprintln(os.Stderr)
			fmt.Fprintln(os.Stderr, hint)
		}
		return nil
	}

	if sortField != "" {
		sortAgentsByField(agents)
	} else if sortByTime {
		sort.Slice(agents, func(i, j int) bool {
			ti := agentActivityTime(agents[i])
			tj := agentActivityTime(agents[j])
			return ti.After(tj)
		})
	}

	if outputFormat == "json" {
		if agents == nil {
			agents = []api.AgentInfo{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(agents)
	}

	if len(agents) == 0 {
		if all {
			fmt.Println("No active agents found across any projects.")
		} else {
			fmt.Println("No active agents found in the current project.")
		}
		return nil
	}

	rows := make([]agentListRow, len(agents))
	for i, a := range agents {
		rows[i] = formatAgentListRow(a)
	}
	cols := selectAgentListColumns(agents, rows, all, listWide, listTerminalWidth())

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	writeAgentListTable(w, cols, agents, rows)
	_ = w.Flush()
	if hint := provisionedOnlyListHint(agents, all); hint != "" {
		// stderr, so scripts that parse the table on stdout are unaffected.
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, hint)
	}
	return nil
}

// listTerminalWidth returns stdout's terminal width in columns, or 0 when
// stdout is not a terminal (or the width cannot be determined). Tests replace it.
var listTerminalWidth = func() int {
	if !textOutputIsTerminal() {
		return 0
	}
	w, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || w <= 0 {
		return 0
	}
	return w
}

type agentListColumn struct {
	header string
	value  func(api.AgentInfo, agentListRow) string
}

var (
	colName         = agentListColumn{"NAME", func(a api.AgentInfo, _ agentListRow) string { return a.Name }}
	colTemplate     = agentListColumn{"TEMPLATE", func(a api.AgentInfo, _ agentListRow) string { return a.Template }}
	colHarnessCfg   = agentListColumn{"HARNESS-CFG", func(_ api.AgentInfo, r agentListRow) string { return r.harnessConfig }}
	colRuntime      = agentListColumn{"RUNTIME", func(a api.AgentInfo, _ agentListRow) string { return a.Runtime }}
	colProject      = agentListColumn{"PROJECT", func(a api.AgentInfo, _ agentListRow) string { return a.Project }}
	colBroker       = agentListColumn{"BROKER", func(_ api.AgentInfo, r agentListRow) string { return r.broker }}
	colPhase        = agentListColumn{"PHASE", func(_ api.AgentInfo, r agentListRow) string { return r.phase }}
	colContainer    = agentListColumn{"CONTAINER", func(_ api.AgentInfo, r agentListRow) string { return r.containerStatus }}
	colLastActivity = agentListColumn{"LAST ACTIVITY", func(_ api.AgentInfo, r agentListRow) string { return r.lastActivity }}
	colDecisions    = agentListColumn{"DECISIONS", func(_ api.AgentInfo, r agentListRow) string { return r.decisions }}
	colLabels       = agentListColumn{"LABELS", func(_ api.AgentInfo, r agentListRow) string { return r.labels }}

	wideAgentListColumns = []agentListColumn{
		colName, colTemplate, colHarnessCfg, colRuntime, colProject, colBroker,
		colPhase, colContainer, colLastActivity, colDecisions, colLabels,
	}
)

// selectAgentListColumns chooses the table columns for scion list.
// With wide, all 11 columns are shown unconditionally. Otherwise, it returns
// the compact default (NAME, TEMPLATE, PHASE, LAST ACTIVITY, LABELS), adding
// PROJECT when all is true or multiple distinct projects are present, and
// DECISIONS when at least one row has active decisions. When termWidth > 0
// (TTY stdout), LABELS and then TEMPLATE are dropped if needed to avoid wrapping.
func selectAgentListColumns(agents []api.AgentInfo, rows []agentListRow, all, wide bool, termWidth int) []agentListColumn {
	if wide {
		return wideAgentListColumns
	}

	showProject := all || hasMultipleProjects(agents)
	showDecisions := false
	for _, r := range rows {
		if r.decisions != "-" {
			showDecisions = true
			break
		}
	}

	cols := make([]agentListColumn, 0, 7)
	cols = append(cols, colName, colTemplate)
	if showProject {
		cols = append(cols, colProject)
	}
	cols = append(cols, colPhase, colLastActivity)
	if showDecisions {
		cols = append(cols, colDecisions)
	}
	cols = append(cols, colLabels)

	if termWidth > 0 {
		for _, droppable := range []string{"LABELS", "TEMPLATE"} {
			if agentListTableWidth(cols, agents, rows) <= termWidth {
				break
			}
			cols = dropAgentListColumn(cols, droppable)
		}
	}
	return cols
}

func hasMultipleProjects(agents []api.AgentInfo) bool {
	var first string
	for _, a := range agents {
		if a.Project == "" {
			continue
		}
		if first == "" {
			first = a.Project
		} else if a.Project != first {
			return true
		}
	}
	return false
}

func agentListTableWidth(cols []agentListColumn, agents []api.AgentInfo, rows []agentListRow) int {
	if len(cols) == 0 {
		return 0
	}
	total := 2 * (len(cols) - 1)
	for _, c := range cols {
		maxW := utf8.RuneCountInString(c.header)
		for i, a := range agents {
			if w := utf8.RuneCountInString(c.value(a, rows[i])); w > maxW {
				maxW = w
			}
		}
		total += maxW
	}
	return total
}

func dropAgentListColumn(cols []agentListColumn, header string) []agentListColumn {
	out := make([]agentListColumn, 0, len(cols))
	for _, c := range cols {
		if c.header != header {
			out = append(out, c)
		}
	}
	return out
}

func writeAgentListTable(w *tabwriter.Writer, cols []agentListColumn, agents []api.AgentInfo, rows []agentListRow) {
	headers := make([]string, len(cols))
	for i, c := range cols {
		headers[i] = c.header
	}
	_, _ = fmt.Fprintln(w, strings.Join(headers, "\t"))
	cells := make([]string, len(cols))
	for i, a := range agents {
		for j, c := range cols {
			cells[j] = c.value(a, rows[i])
		}
		_, _ = fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
}

// formatAgentDecisions formats an agent's aggregate decision-prompt state for
// the DECISIONS column of scion list ("-", "1 open", "2 answered",
// "1 open, 2 answered"). Any unexpected state string from the Hub is
// sanitized via safeText.
func formatAgentDecisions(d *api.AgentDecisionSummary) string {
	if d == nil {
		return "-"
	}
	switch {
	case d.OpenCount > 0 && d.AnsweredCount > 0:
		return fmt.Sprintf("%d open, %d answered", d.OpenCount, d.AnsweredCount)
	case d.OpenCount > 0:
		return fmt.Sprintf("%d open", d.OpenCount)
	case d.AnsweredCount > 0:
		return fmt.Sprintf("%d answered", d.AnsweredCount)
	case d.State != "":
		return safeText(d.State)
	default:
		return "-"
	}
}

// listLabelsMaxRunes caps the LABELS column width in scion list table output.
const listLabelsMaxRunes = 36

// formatListLabels renders an agent's labels for the scion list table: sorted
// comma-separated key=value pairs truncated to listLabelsMaxRunes, or "-" when
// empty.
func formatListLabels(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	return truncateRunes(formatLabelsSorted(m), listLabelsMaxRunes, true)
}

// provisionedOnlyHintMaxNames caps the agent names the scion list hint shows.
const provisionedOnlyHintMaxNames = 5

// provisionedOnlyListHint returns the line scion list prints after the table
// when agents are provisioned but not started (ptone/scion#2875), or "".
// With all (agents from several projects) names carry their project.
func provisionedOnlyListHint(agents []api.AgentInfo, all bool) string {
	var pending []api.AgentInfo
	for _, a := range agents {
		if a.ProvisionedOnly && a.Phase == string(state.PhaseCreated) {
			pending = append(pending, a)
		}
	}
	label := func(a api.AgentInfo) string {
		if all && a.Project != "" {
			return a.Project + "/" + a.Name
		}
		return a.Name
	}
	switch len(pending) {
	case 0:
		return ""
	case 1:
		a := pending[0]
		if all && a.Project != "" {
			return fmt.Sprintf("Agent '%s' is provisioned but not started. Run '%s' in project %s to start it.",
				label(a), createStartCommand(a.Name, ""), a.Project)
		}
		return createNotStartedHint(a.Name, "")
	default:
		var names []string
		for _, a := range pending {
			if len(names) == provisionedOnlyHintMaxNames {
				break
			}
			names = append(names, label(a))
		}
		more := ""
		if extra := len(pending) - len(names); extra > 0 {
			more = fmt.Sprintf(" and %d more", extra)
		}
		return fmt.Sprintf("%d agents are provisioned but not started (%s%s). Run '%s' to start one.",
			len(pending), strings.Join(names, ", "), more, createStartCommand("NAME", ""))
	}
}

// lastActivityReasonMaxRunes caps the harness_error reason shown in the
// LAST ACTIVITY column.
const lastActivityReasonMaxRunes = 40

// formatAgentLastActivity is formatLastActivity with the context a few
// activities carry (the agent-controlled reason goes through safeTableCell): harness_error shows its reason ("harness error:
// model API: APIError (status 400), 2m ago") and stalled the activity it
// was stalled from ("stalled (was executing), 6m ago").
func formatAgentLastActivity(a api.AgentInfo, t time.Time) string {
	label := a.Activity
	switch state.Activity(a.Activity) {
	case state.ActivityHarnessError, state.ActivityQuotaExhausted, state.ActivityDegenerateOutput:
		label = state.Activity(a.Activity).DisplayLabel()
		if a.Detail != nil && a.Detail.Message != "" {
			label += ": " + truncateRunes(safeTableCell(a.Detail.Message), lastActivityReasonMaxRunes, true)
		}
	case state.ActivityStalled:
		if a.StallReason == "session_start_timeout" {
			label = "stalled (harness did not start session — check auth/logs)"
		} else {
			if a.StalledFromActivity != "" {
				label = fmt.Sprintf("%s (was %s)", a.Activity, state.Activity(a.StalledFromActivity).DisplayLabel())
			}
			if a.Detail != nil && a.Detail.Message == state.StalledNoHookActivityHint {
				label += ": " + a.Detail.Message
			}
		}
	default:
		return formatLastActivity(a.Activity, t)
	}
	if t.IsZero() {
		return label
	}
	return fmt.Sprintf("%s, %s", label, clitime.Ago(t))
}

// formatLastActivity formats a status and timestamp as a combined "activity, time ago" string.
func formatLastActivity(status string, t time.Time) string {
	timePart := "-"
	if !t.IsZero() {
		timePart = clitime.Ago(t)
	}
	if status == "" || status == "WORKING" || status == "working" {
		return timePart
	}
	// The initializing activity is shown as "starting".
	status = state.Activity(status).DisplayLabel()
	if timePart == "-" {
		return status
	}
	return fmt.Sprintf("%s, %s", status, timePart)
}

// provisionedPhaseLabel shows phase "created" as "created (not started)"
// when the Hub reports the agent provisioned but not started
// (ptone/scion#2929), so it does not read as a stuck start.
func provisionedPhaseLabel(phase string, provisionedOnly bool) string {
	if provisionedOnly && phase == string(state.PhaseCreated) {
		return phase + " (not started)"
	}
	return phase
}

// hubAgentPhaseActivity returns the phase and activity for a Hub agent,
// preferring the structured Phase/Activity fields from the API response
// and falling back to deriving them from the legacy Status field.
func hubAgentPhaseActivity(phase, activity, status string) (string, string) {
	if phase != "" {
		return phase, activity
	}
	return hubStatusToPhaseActivity(status)
}

// hubStatusToPhaseActivity maps a hubclient Status string to Phase and Activity.
// The Hub API may return a single Status field that represents either a phase
// or an activity (e.g. "running", "stopped", "waiting_for_input").
func hubStatusToPhaseActivity(status string) (string, string) {
	// Terminal activities (crashed, limits_exceeded) belong to the stopped phase.
	a := state.Activity(status)
	if a.IsTerminal() {
		return string(state.PhaseStopped), status
	}
	// Check if the status is a known activity. DisplayStatus() emits "suspended"
	// for suspended agents even when they retain an activity, so a bare activity
	// string on the legacy Status field always belongs to the running phase.
	if a.IsValid() && a != "" {
		return string(state.PhaseRunning), status
	}
	// Check if it is a known phase
	p := state.Phase(status)
	if p.IsValid() {
		return status, ""
	}
	// Unknown value — treat as phase for backward compat
	if status == "" {
		return "", ""
	}
	return status, ""
}

// updateAgentNameCache updates the agent name cache with the given Hub agents.
// This is called after successful Hub API calls to keep the completion cache fresh.
func updateAgentNameCache(agents []hubclient.Agent) {
	if len(agents) == 0 {
		return
	}

	// Extract agent names
	names := make([]string, 0, len(agents))
	for _, a := range agents {
		if a.Name != "" {
			names = append(names, a.Name)
		}
	}

	// Generate cache key for the current project path
	resolvedPath, _ := config.GetResolvedProjectDir(projectPath)
	if resolvedPath == "" {
		return
	}

	cacheKey := agentcache.GenerateCacheKey(resolvedPath)

	// Write to cache (silently ignore errors)
	_ = agentcache.WriteCache(cacheKey, names)
}

func init() {
	rootCmd.AddCommand(listCmd)
	listCmd.Flags().BoolVarP(&listAll, "all", "a", false, "List all agents across all projects")
	listCmd.Flags().BoolVar(&listDeleted, "deleted", false, "Include soft-deleted agents in listing")
	listCmd.Flags().BoolVarP(&listRunning, "running", "r", false, "Only show agents that are not stopped or errored")
	listCmd.Flags().BoolVar(&listWide, "wide", false, "Show all table columns (including harness config, runtime, project, broker, container, and decisions)")
	listCmd.Flags().BoolVarP(&sortByTime, "time", "t", false, "Sort by last activity, most recent first")
	listCmd.Flags().StringVar(&filterPhase, "phase", "", "Filter by lifecycle phase (running, stopped, error, ...)")
	listCmd.Flags().StringVar(&filterActivity, "activity", "", "Filter by runtime activity (thinking, waiting_for_input, ...)")
	listCmd.Flags().StringVar(&filterTemplate, "template", "", "Filter by template name")
	listCmd.Flags().StringVar(&sortField, "sort", "", "Sort by field (name, phase, created, updated, last-seen)")
	listCmd.Flags().BoolVar(&sortReverse, "reverse", false, "Reverse sort order")
	listCmd.Flags().StringArrayVar(&filterLabels, "label", nil, "Filter by label in key=value format (repeatable)")
	listCmd.Flags().IntVar(&listCount, "count", 0, "Maximum number of agents to return (default: server limit)")

	// Attribute filters.
	listCmd.Flags().StringVar(&filterOwner, "owner", "", "Filter by owner: a user ID, name, email, or the reserved value \"me\"")
	listCmd.Flags().StringVar(&filterBroker, "broker", "", "Filter by runtime broker name or ID")
	listCmd.Flags().StringVar(&filterHarness, "harness", "", "Filter by harness-config name")

	// Relationship filters. NoOptDefVal lets both
	// `--descendants` and `--descendants=<agent>` parse: the bare form
	// infers the reference (calling agent in agent mode, calling user
	// otherwise) — see resolveRelationshipReference.
	listCmd.Flags().StringVar(&filterDescendants, "descendants", "", "List every agent descended from the reference (default: self)")
	listCmd.Flags().Lookup("descendants").NoOptDefVal = scopeInferSentinel
	listCmd.Flags().StringVar(&filterAncestors, "ancestors", "", "List the agents in the reference's ancestry chain (default: self)")
	listCmd.Flags().Lookup("ancestors").NoOptDefVal = scopeInferSentinel
	listCmd.Flags().StringVar(&filterLineage, "lineage", "", "List the reference's creation-tree neighborhood: its direct parent agent plus all of that parent's descendants, bounded to the reference's project. A reference whose parent is a user, or whose only recorded parent is an agent you cannot see, is its own root (default: self)")
	listCmd.Flags().Lookup("lineage").NoOptDefVal = scopeInferSentinel
	listCmd.MarkFlagsMutuallyExclusive("descendants", "ancestors", "lineage")
}
