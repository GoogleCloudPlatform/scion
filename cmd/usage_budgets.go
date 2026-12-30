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
	"io"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// errUsageBudgetsExperimentDisabled is returned when the Hub responds with 404
// "route not found" (or any 404 on /api/v1/me/usage/budgets), indicating that
// tokenomics.token_budgets (or tokenomics.usage_ledger) is disabled.
var errUsageBudgetsExperimentDisabled = errors.New("token budgets are not enabled on this Hub (requires experiments tokenomics.usage_ledger and tokenomics.token_budgets)")

type usageBudgetsFlags struct {
	user           string
	group          string
	agent          string
	contextProject string
	explain        string
	explainProject string
}

type usageBudgetsOverrideFlags struct {
	until  string
	clear  bool
	user   string
	reason string
}

func newUsageBudgetsCmd() *cobra.Command {
	var f usageBudgetsFlags
	cmd := &cobra.Command{
		Use:   "budgets",
		Short: "Show active operational quotas, token budgets, and enforcement state",
		Long: `Show active operational quotas, raw-token budgets, estimated USD cost budgets,
consumption, weekly pacing, enforcement state, and overrides.

By default, scopes to the current project when invoked inside one (or the
calling agent's own project in agent mode), and otherwise to your own user
budgets (/api/v1/me/usage/budgets).

Use --context-project to view your authorized personal summary alongside the
selected project's shared pool and your deduplicated shared team pools, showing
the tightest blocking quota for that context.

Use --explain <limit-name> to inspect the revision-grouped weighted contribution
breakdown for a visible operational quota row.

Requires both the tokenomics.usage_ledger and tokenomics.token_budgets
experiments on the Hub (and tokenomics.operational_quotas for weighted quotas).

Examples:
  scion usage budgets
  scion usage budgets --project my-proj
  scion usage budgets --user me
  scion usage budgets --context-project my-proj
  scion usage budgets --user <user-id>
  scion usage budgets --group platform
  scion usage budgets --agent my-agent
  scion usage budgets --explain llm_units_per_user_week
  scion usage budgets --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUsageBudgets(cmd, f)
		},
	}

	cmd.Flags().StringVar(&f.user, "user", "", `Query budgets for a user ID (or "me" for the current user)`)
	cmd.Flags().StringVar(&f.group, "group", "", "Query pooled budgets for a group ID or slug")
	cmd.Flags().StringVar(&f.agent, "agent", "", "Query operational quota budgets for an agent ID or slug")
	cmd.Flags().StringVar(&f.contextProject, "context-project", "", "Project ID or slug for personal summary with deduplicated shared team pools")
	cmd.Flags().StringVar(&f.explain, "explain", "", "Show revision-grouped weighted contribution breakdown for a visible limit name")
	cmd.Flags().StringVar(&f.explainProject, "explain-project", "", "Optional project ID or slug disambiguator for --explain")

	markFlagsForMode(cmd, ModeHuman, "user", "group", "context-project")
	cmd.AddCommand(newUsageBudgetsOverrideCmd())
	return cmd
}

func newUsageBudgetsOverrideCmd() *cobra.Command {
	var f usageBudgetsOverrideFlags
	cmd := &cobra.Command{
		Use:   "override <budget-id>",
		Short: "Temporarily override or clear a token budget breach",
		Long: `Set or clear a temporary override on an active token budget state row.

Reads the current budget state_version before submitting the override and
automatically retries once on a 412 Precondition Failed conflict.

By default, targets the current project (or --project). Pass --user <id> to
override a user or user_project budget (hub admin only).

Examples:
  scion usage budgets override <budget-id> --until 2h
  scion usage budgets override <budget-id> --until 1d --reason "release crunch"
  scion usage budgets override <budget-id> --until 2026-11-28T23:59:59Z --project my-proj
  scion usage budgets override <budget-id> --clear --project my-proj
  scion usage budgets override <budget-id> --until 4h --user <user-id>`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUsageBudgetsOverride(cmd, args[0], f)
		},
	}

	cmd.Flags().StringVar(&f.until, "until", "", "Override expiry (RFC 3339 timestamp or positive duration such as 30m, 2h, 1d)")
	cmd.Flags().BoolVar(&f.clear, "clear", false, "Clear an active override (sets override_until to null)")
	cmd.Flags().StringVar(&f.user, "user", "", `Target user ID (or "me") for user-scoped budget override (hub admin only)`)
	cmd.Flags().StringVar(&f.reason, "reason", "", "Optional audit reason recorded with the override")

	return cmd
}

func runUsageBudgets(cmd *cobra.Command, f usageBudgetsFlags) error {
	mode := resolveMode()
	if err := checkFlagsForMode(cmd, mode); err != nil {
		return err
	}

	explicitProject := (projectPath != "" && projectSource != targetSourceContext) || globalMode
	userRef := strings.TrimSpace(f.user)
	groupRef := strings.TrimSpace(f.group)
	agentRef := strings.TrimSpace(f.agent)
	contextProjRef := strings.TrimSpace(f.contextProject)
	explainRef := strings.TrimSpace(f.explain)
	explainProjRef := strings.TrimSpace(f.explainProject)

	if explainProjRef != "" && explainRef == "" {
		return newUsageError("--explain-project requires --explain")
	}

	if contextProjRef != "" {
		if explicitProject || groupRef != "" || agentRef != "" || (userRef != "" && !strings.EqualFold(userRef, "me")) {
			return newUsageError("--context-project can only be used with personal budgets (default or --user me)")
		}
	} else {
		scopeCount := 0
		if explicitProject {
			scopeCount++
		}
		if userRef != "" {
			scopeCount++
		}
		if groupRef != "" {
			scopeCount++
		}
		if agentRef != "" {
			scopeCount++
		}
		if scopeCount > 1 {
			return newUsageError("at most one of --project/--global, --user, --group, or --agent may be specified")
		}
	}

	client, uat, err := usageLoadHubClient()
	if err != nil {
		return err
	}

	parentCtx := cmd.Context()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()

	wantJSON := isJSONOutput()

	var explainProjID string
	if explainProjRef != "" {
		id, _, rerr := resolveUsageProjectRef(ctx, client, uat, explainProjRef)
		if rerr != nil {
			return rerr
		}
		explainProjID = id
	}

	if groupRef != "" {
		var groupOpts *hubclient.GroupBudgetsQueryOptions
		if explainRef != "" || explainProjID != "" {
			groupOpts = &hubclient.GroupBudgetsQueryOptions{
				ExplainLimit:     explainRef,
				ExplainProjectID: explainProjID,
			}
		}
		resp, err := client.Usage().GetGroupBudgets(ctx, groupRef, groupOpts)
		if err != nil {
			return formatUsageBudgetAPIError(err, true, false)
		}
		if wantJSON {
			return writeUsageRawJSON(cmd.OutOrStdout(), resp.Raw, resp)
		}
		writeGroupUsageBudgetsTable(cmd.OutOrStdout(), resp)
		return nil
	}

	var contextProjID, contextProjLabel string
	if contextProjRef != "" {
		id, label, rerr := resolveUsageProjectRef(ctx, client, uat, contextProjRef)
		if rerr != nil {
			return rerr
		}
		contextProjID = id
		contextProjLabel = label
	}

	var budgetOpts *hubclient.BudgetQueryOptions
	if contextProjID != "" || explainRef != "" || explainProjID != "" {
		budgetOpts = &hubclient.BudgetQueryOptions{
			ContextProjectID: contextProjID,
			ExplainLimit:     explainRef,
			ExplainProjectID: explainProjID,
		}
	}

	var (
		resp         *hubclient.UsageBudgetsResponse
		entityScoped bool
	)
	switch {
	case agentRef != "":
		agentID, resolveErr := resolveUsageAgentID(ctx, client, uat, agentRef)
		if resolveErr != nil {
			return resolveErr
		}
		entityScoped = true
		resp, err = client.Usage().GetAgentBudgets(ctx, agentID, budgetOpts)
	case contextProjID != "":
		entityScoped = true
		resp, err = client.Usage().GetMeBudgetsWithOptions(ctx, budgetOpts)
	case userRef != "":
		if strings.EqualFold(userRef, "me") {
			resp, err = client.Usage().GetMeBudgetsWithOptions(ctx, budgetOpts)
		} else {
			entityScoped = true
			resp, err = client.Usage().GetUserBudgetsWithOptions(ctx, userRef, budgetOpts)
		}
	case explicitProject:
		res, resolveErr := usageResolveProject(ctx, client, uat, true)
		if resolveErr != nil {
			return resolveErr
		}
		if res.UnlinkedDir != "" {
			return unlinkedScopeProjectError(res.UnlinkedDir)
		}
		if res.ID == "" {
			return errCannotInferProject
		}
		entityScoped = true
		resp, err = client.Usage().GetProjectBudgetsWithOptions(ctx, res.ID, budgetOpts)
	case mode == ModeAgent:
		res, resolveErr := usageResolveProject(ctx, client, uat, true)
		if resolveErr != nil {
			return resolveErr
		}
		if res.ID == "" {
			return errors.New("cannot determine the agent's project")
		}
		entityScoped = true
		resp, err = client.Usage().GetProjectBudgetsWithOptions(ctx, res.ID, budgetOpts)
	default:
		res, resolveErr := usageResolveProject(ctx, client, uat, false)
		if resolveErr != nil {
			return resolveErr
		}
		if res.ID != "" {
			entityScoped = true
			resp, err = client.Usage().GetProjectBudgetsWithOptions(ctx, res.ID, budgetOpts)
		} else {
			if res.UnlinkedDir != "" {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: directory project %s is not linked to a hub; showing your user budgets (/me) instead.\n", res.UnlinkedDir)
			}
			resp, err = client.Usage().GetMeBudgetsWithOptions(ctx, budgetOpts)
		}
	}
	if err != nil {
		return formatUsageBudgetAPIError(err, entityScoped, false)
	}

	if wantJSON {
		return writeUsageRawJSON(cmd.OutOrStdout(), resp.Raw, resp)
	}
	projectLabels := map[string]string{}
	if contextProjID != "" && contextProjLabel != "" {
		projectLabels[contextProjID] = contextProjLabel
	}
	writeUsageBudgetsTableWithLabels(cmd.OutOrStdout(), resp, projectLabels)
	return nil
}

// resolveUsageProjectRef resolves a project UUID, slug, or name for usage
// budget query flags (--context-project, --explain-project).
func resolveUsageProjectRef(ctx context.Context, client hubclient.Client, uat bool, ref string) (string, string, error) {
	if _, err := uuid.Parse(ref); err == nil {
		return ref, ref, nil
	}
	if client == nil || client.Projects() == nil {
		return ref, ref, nil
	}
	id, disp, err := resolveHubProjectByRef(ctx, client, ref, uat)
	if err != nil {
		return "", "", err
	}
	label := ref
	if disp != "" {
		if idx := strings.Index(disp, " ("); idx > 0 {
			label = disp[:idx]
		} else {
			label = disp
		}
	}
	return id, label, nil
}

func runUsageBudgetsOverride(cmd *cobra.Command, rawBudgetID string, f usageBudgetsOverrideFlags) error {
	budgetID := strings.TrimSpace(rawBudgetID)
	if budgetID == "" {
		return newUsageError("budget ID is required")
	}

	untilRaw := strings.TrimSpace(f.until)
	if untilRaw == "" && !f.clear {
		return newUsageError("one of --until or --clear is required")
	}
	if untilRaw != "" && f.clear {
		return newUsageError("--until and --clear are mutually exclusive")
	}

	var overrideUntil *time.Time
	if untilRaw != "" {
		parsed, err := parseBudgetOverrideUntil(untilRaw, clitime.Now())
		if err != nil {
			return newUsageError("%s", err.Error())
		}
		overrideUntil = &parsed
	}

	explicitProject := (projectPath != "" && projectSource != targetSourceContext) || globalMode
	userRef := strings.TrimSpace(f.user)
	if explicitProject && userRef != "" {
		return newUsageError("at most one of --project/--global or --user may be specified")
	}

	client, uat, err := usageLoadHubClient()
	if err != nil {
		return err
	}

	parentCtx := cmd.Context()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()

	var (
		scopeDesc    string
		entityScoped bool
		fetchBudgets func(context.Context) (*hubclient.UsageBudgetsResponse, error)
		apply        func(context.Context, string, *hubclient.OverrideUsageBudgetRequest) (*hubclient.UsageBudgetEntry, error)
	)

	if userRef != "" {
		if strings.EqualFold(userRef, "me") {
			scopeDesc = "user (me)"
			entityScoped = false
			fetchBudgets = func(ctx context.Context) (*hubclient.UsageBudgetsResponse, error) {
				return client.Usage().GetMeBudgets(ctx)
			}
			apply = func(ctx context.Context, targetID string, req *hubclient.OverrideUsageBudgetRequest) (*hubclient.UsageBudgetEntry, error) {
				return client.Usage().OverrideUserBudget(ctx, targetID, budgetID, req)
			}
		} else {
			scopeDesc = fmt.Sprintf("user (%s)", userRef)
			entityScoped = true
			fetchBudgets = func(ctx context.Context) (*hubclient.UsageBudgetsResponse, error) {
				return client.Usage().GetUserBudgets(ctx, userRef)
			}
			apply = func(ctx context.Context, _ string, req *hubclient.OverrideUsageBudgetRequest) (*hubclient.UsageBudgetEntry, error) {
				return client.Usage().OverrideUserBudget(ctx, userRef, budgetID, req)
			}
		}
	} else {
		res, resolveErr := usageResolveProject(ctx, client, uat, true)
		if resolveErr != nil {
			return resolveErr
		}
		if res.UnlinkedDir != "" {
			return unlinkedScopeProjectError(res.UnlinkedDir)
		}
		if res.ID == "" {
			return errCannotInferProject
		}
		projectID := res.ID
		scopeDesc = fmt.Sprintf("project (%s)", projectID)
		entityScoped = true
		fetchBudgets = func(ctx context.Context) (*hubclient.UsageBudgetsResponse, error) {
			return client.Usage().GetProjectBudgets(ctx, projectID)
		}
		apply = func(ctx context.Context, _ string, req *hubclient.OverrideUsageBudgetRequest) (*hubclient.UsageBudgetEntry, error) {
			return client.Usage().OverrideProjectBudget(ctx, projectID, budgetID, req)
		}
	}

	reason := strings.TrimSpace(f.reason)
	var updated *hubclient.UsageBudgetEntry
	for attempt := 0; attempt < 2; attempt++ {
		budgetsResp, fetchErr := fetchBudgets(ctx)
		if fetchErr != nil {
			return formatUsageBudgetAPIError(fetchErr, entityScoped, false)
		}

		var match *hubclient.UsageBudgetEntry
		for i := range budgetsResp.Budgets {
			if budgetsResp.Budgets[i].ID == budgetID {
				match = &budgetsResp.Budgets[i]
				break
			}
		}
		if match == nil {
			if attempt > 0 {
				return fmt.Errorf("budget %q is no longer present in %s after retry", budgetID, scopeDesc)
			}
			return fmt.Errorf("budget %q not found in active %s budgets (only budgets with an active state row can be overridden)", budgetID, scopeDesc)
		}
		if match.StateVersion <= 0 {
			return fmt.Errorf("budget %q has no valid state_version (%d); cannot submit override", budgetID, match.StateVersion)
		}

		ver := match.StateVersion
		req := &hubclient.OverrideUsageBudgetRequest{
			OverrideUntil: overrideUntil,
			StateVersion:  &ver,
			Reason:        reason,
		}
		targetScopeID := budgetsResp.Scope.ID
		entry, ovErr := apply(ctx, targetScopeID, req)
		if ovErr == nil {
			updated = entry
			break
		}
		if isBudgetAPIStatus(ovErr, http.StatusPreconditionFailed) {
			if attempt == 0 {
				continue
			}
			return fmt.Errorf("budget %s was modified concurrently (412 Precondition Failed after retry); re-run the command to try again", budgetID)
		}
		return formatUsageBudgetAPIError(ovErr, true, true)
	}

	if isJSONOutput() {
		return writeUsageRawJSON(cmd.OutOrStdout(), updated.Raw, updated)
	}
	writeUsageBudgetOverrideResult(cmd.OutOrStdout(), updated, f.clear)
	return nil
}

// parseBudgetOverrideUntil parses an RFC 3339 timestamp or a positive duration
// (standard Go duration such as "30m", "2h", "1h30m", or day-suffixed duration
// such as "1d", "2d12h") relative to now.
func parseBudgetOverrideUntil(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("--until value must not be empty")
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), nil
	}
	d, err := parseBudgetDuration(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid --until %q: expected an RFC 3339 timestamp (e.g. 2026-11-28T23:59:59Z) or positive duration (e.g. 30m, 2h, 1d)", raw)
	}
	if d <= 0 {
		return time.Time{}, fmt.Errorf("--until duration %q must be positive", raw)
	}
	return now.UTC().Add(d), nil
}

// parseBudgetDuration parses Go time.ParseDuration values and additionally
// supports leading integer day units ("1d", "2d12h", "1d30m").
func parseBudgetDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, errors.New("empty duration")
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return time.ParseDuration(s)
	}
	if idx := strings.IndexByte(s, 'd'); idx >= 0 {
		daysStr := s[:idx]
		if daysStr == "" {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		days, err := strconv.ParseInt(daysStr, 10, 64)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		total := time.Duration(days) * 24 * time.Hour
		rest := s[idx+1:]
		if rest != "" {
			sub, err := time.ParseDuration(rest)
			if err != nil || sub < 0 {
				return 0, fmt.Errorf("invalid duration %q", s)
			}
			total += sub
		}
		return total, nil
	}
	return time.ParseDuration(s)
}

func isBudgetAPIStatus(err error, status int) bool {
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == status
}

func formatUsageBudgetAPIError(err error, entityScoped, isOverride bool) error {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.StatusCode {
	case http.StatusNotFound:
		if !entityScoped || strings.EqualFold(strings.TrimSpace(apiErr.Message), "route not found") {
			return errUsageBudgetsExperimentDisabled
		}
		return fmt.Errorf("%w (if the target exists, verify experiments tokenomics.usage_ledger and tokenomics.token_budgets are enabled on this Hub)", err)
	case http.StatusForbidden:
		if isOverride {
			return fmt.Errorf("permission denied overriding budget (requires project admin for project budgets or hub admin for user budgets): %w", err)
		}
		return fmt.Errorf("permission denied reading token budgets: %w", err)
	case http.StatusPreconditionFailed:
		return fmt.Errorf("budget state changed concurrently (412 Precondition Failed; state_version mismatch): %w", err)
	case http.StatusPreconditionRequired:
		return fmt.Errorf("budget override requires state_version (428 Precondition Required): %w", err)
	default:
		return err
	}
}

// budgetDisplayRow normalizes UsageBudgetEntry and GroupBudgetItem so both
// share exact thousandths formatting, pacing, enforcement/observation display,
// and revision-grouped contribution breakdown rendering.
type budgetDisplayRow struct {
	id                   string
	limitName            string
	unit                 string
	scopeKind            string
	scopeID              string
	groupName            string
	projectScopeID       string
	windowStartUTC       time.Time
	windowEndUTC         time.Time
	cap                  *int64
	capExact             *string
	tokenAction          string
	consumed             int64
	consumedExact        *string
	lastReceiptAt        *time.Time
	coverage             string
	unmeteredCalls       int64
	saturated            bool
	observationStartedAt *time.Time
	collectionComplete   *bool
	hadGap               bool
	canBlock             *bool
	contributions        []hubclient.QuotaContribution
	state                string
	overrideUntil        *time.Time
	asOf                 time.Time
}

func displayRowFromEntry(b hubclient.UsageBudgetEntry, fallbackAsOf time.Time) budgetDisplayRow {
	asOf := b.AsOf
	if asOf.IsZero() {
		asOf = fallbackAsOf
	}
	return budgetDisplayRow{
		id:                   b.ID,
		limitName:            b.LimitName,
		unit:                 b.Unit,
		scopeKind:            b.ScopeKind,
		scopeID:              b.ScopeID,
		groupName:            b.GroupName,
		projectScopeID:       b.ProjectScopeID,
		windowStartUTC:       b.WindowStartUTC,
		windowEndUTC:         b.WindowEndUTC,
		cap:                  b.Cap,
		capExact:             b.CapExact,
		tokenAction:          b.TokenAction,
		consumed:             b.Consumed,
		consumedExact:        b.ConsumedExact,
		lastReceiptAt:        b.LastReceiptAt,
		coverage:             b.Coverage,
		unmeteredCalls:       b.UnmeteredCalls,
		saturated:            b.Saturated,
		observationStartedAt: b.ObservationStartedAt,
		collectionComplete:   b.CollectionComplete,
		hadGap:               b.HadGap,
		canBlock:             b.CanBlock,
		contributions:        b.Contributions,
		state:                b.State,
		overrideUntil:        b.OverrideUntil,
		asOf:                 asOf,
	}
}

func displayRowFromGroupItem(b hubclient.GroupBudgetItem, fallbackAsOf time.Time) budgetDisplayRow {
	asOf := b.AsOf
	if asOf.IsZero() {
		asOf = fallbackAsOf
	}
	return budgetDisplayRow{
		id:                   b.ID,
		limitName:            b.LimitName,
		unit:                 b.Unit,
		scopeKind:            b.ScopeKind,
		scopeID:              b.ScopeID,
		projectScopeID:       b.ProjectScopeID,
		windowStartUTC:       b.WindowStartUTC,
		windowEndUTC:         b.WindowEndUTC,
		cap:                  b.Cap,
		capExact:             b.CapExact,
		tokenAction:          b.TokenAction,
		consumed:             b.Consumed,
		consumedExact:        b.ConsumedExact,
		lastReceiptAt:        b.LastReceiptAt,
		coverage:             b.Coverage,
		unmeteredCalls:       b.UnmeteredCalls,
		saturated:            b.Saturated,
		observationStartedAt: b.ObservationStartedAt,
		collectionComplete:   b.CollectionComplete,
		hadGap:               b.HadGap,
		canBlock:             b.CanBlock,
		contributions:        b.Contributions,
		state:                b.State,
		overrideUntil:        b.OverrideUntil,
		asOf:                 asOf,
	}
}

func writeUsageBudgetsTable(out io.Writer, resp *hubclient.UsageBudgetsResponse) {
	writeUsageBudgetsTableWithLabels(out, resp, nil)
}

func writeAgentQuotasSection(out io.Writer, resp *hubclient.UsageBudgetsResponse) {
	if resp == nil || (len(resp.Budgets) == 0 && len(resp.Interventions) == 0) {
		return
	}
	if len(resp.Budgets) > 0 {
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "Agent Quotas:")
		rows := make([]budgetDisplayRow, 0, len(resp.Budgets))
		for _, b := range resp.Budgets {
			rows = append(rows, displayRowFromEntry(b, resp.AsOf))
		}
		writeBudgetPacingSummary(out, resp.Scope.Kind, rows, nil)
		writeBudgetRowsTable(out, rows, false)
	}
	if len(resp.Interventions) > 0 {
		writeQuotaInterventionsSection(out, resp.Interventions)
	}
}

func writeUsageBudgetsTableWithLabels(out io.Writer, resp *hubclient.UsageBudgetsResponse, projectLabels map[string]string) {
	if resp == nil {
		return
	}

	scopeLabel := resp.Scope.Kind
	if resp.Scope.ID != "" {
		scopeLabel = fmt.Sprintf("%s (%s)", resp.Scope.Kind, resp.Scope.ID)
	}
	_, _ = fmt.Fprintf(out, "Scope:   %s\n", scopeLabel)
	_, _ = fmt.Fprintf(out, "As of:   %s\n", clitime.Format(resp.AsOf, clitime.Minute))

	rows := make([]budgetDisplayRow, 0, len(resp.Budgets))
	hasGroupPool := false
	for _, b := range resp.Budgets {
		if b.ScopeKind == "group" {
			hasGroupPool = true
		}
		rows = append(rows, displayRowFromEntry(b, resp.AsOf))
	}

	writeBudgetPacingSummary(out, resp.Scope.Kind, rows, projectLabels)
	_, _ = fmt.Fprintln(out)

	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "No active token budgets.")
	} else {
		writeBudgetRowsTable(out, rows, false)
		if hasGroupPool {
			_, _ = fmt.Fprintln(out)
			_, _ = fmt.Fprintln(out, "Note: shared team pools are non-additive across overlapping groups; do not sum remaining balances or compare USD budgets to quota units.")
		}
	}
	if len(resp.Interventions) > 0 {
		writeQuotaInterventionsSection(out, resp.Interventions)
	}
}

func writeGroupUsageBudgetsTable(out io.Writer, resp *hubclient.GroupUsageBudgetsResponse) {
	if resp == nil {
		return
	}

	scopeLabel := resp.Scope.Kind
	if resp.Scope.ID != "" {
		scopeLabel = fmt.Sprintf("%s (%s)", resp.Scope.Kind, resp.Scope.ID)
	}
	_, _ = fmt.Fprintf(out, "Scope:   %s\n", scopeLabel)
	if resp.GroupName != "" {
		_, _ = fmt.Fprintf(out, "Group:   %s\n", resp.GroupName)
	}
	_, _ = fmt.Fprintf(out, "As of:   %s\n", clitime.Format(resp.AsOf, clitime.Minute))

	rows := make([]budgetDisplayRow, 0, len(resp.Budgets))
	for _, b := range resp.Budgets {
		rows = append(rows, displayRowFromGroupItem(b, resp.AsOf))
	}
	writeBudgetPacingSummary(out, resp.Scope.Kind, rows, nil)
	_, _ = fmt.Fprintln(out)

	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "No active token budgets.")
	} else {
		writeBudgetRowsTable(out, rows, true)

		for _, b := range resp.Budgets {
			if len(b.Members) == 0 {
				continue
			}
			_, _ = fmt.Fprintln(out)
			_, _ = fmt.Fprintf(out, "Members (%s, %s):\n", b.LimitName, formatBudgetScope(b.ScopeKind, b.ScopeID, b.ProjectScopeID))
			mtw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			if b.Unit == "usd_micros" {
				_, _ = fmt.Fprintln(mtw, "MEMBER\tCOST (est.)\tTOKENS\tCALLS\tEVENTS")
				for _, m := range b.Members {
					costCell := usageUnknownCell
					if m.CostUSDMicros != nil {
						costCell = pricing.FormatUSDMicros(*m.CostUSDMicros)
						if m.CostUnpricedEvents > 0 || m.UnmeteredEvents > 0 {
							costCell += "*"
						}
					}
					_, _ = fmt.Fprintf(mtw, "%s\t%s\t%s\t%s\t%s\n",
						formatGroupBudgetMember(m),
						costCell,
						formatCommaInt(m.TokensSummable),
						formatCommaInt(m.Calls),
						formatCommaInt(m.Events),
					)
				}
			} else {
				_, _ = fmt.Fprintln(mtw, "MEMBER\tTOKENS\tCALLS\tEVENTS")
				for _, m := range b.Members {
					_, _ = fmt.Fprintf(mtw, "%s\t%s\t%s\t%s\n",
						formatGroupBudgetMember(m),
						formatCommaInt(m.TokensSummable),
						formatCommaInt(m.Calls),
						formatCommaInt(m.Events),
					)
				}
			}
			_ = mtw.Flush()
		}
	}

	if resp.NonAdditive {
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "Note: pooled group budgets are non-additive across overlapping groups; spend by members in multiple budgeted groups is charged in full to each group.")
	}
}

func writeBudgetRowsTable(out io.Writer, rows []budgetDisplayRow, isGroupView bool) {
	showObservation := false
	showLastReceipt := false
	showEnforcement := false
	hasCostBudget := false
	hasPartialCost := false
	hasPartialQuota := false
	hasSaturated := false
	hasStopAndPause := false
	for _, r := range rows {
		if r.collectionComplete != nil || r.observationStartedAt != nil || r.hadGap {
			showObservation = true
		}
		if r.lastReceiptAt != nil && !r.lastReceiptAt.IsZero() {
			showLastReceipt = true
		}
		if r.canBlock != nil {
			showEnforcement = true
		}
		if r.unit == "usd_micros" {
			hasCostBudget = true
			if r.coverage == "partial" {
				hasPartialCost = true
			}
		}
		if r.unit == "quota_millis" && r.coverage == "partial" {
			hasPartialQuota = true
		}
		if r.saturated {
			hasSaturated = true
		}
		if r.tokenAction == "stop_and_pause" {
			hasStopAndPause = true
		}
	}

	headers := []string{"ID", "LIMIT", "SCOPE", "WINDOW", "CONSUMED / CAP", "PERCENT", "REMAINING", "STATE"}
	if showEnforcement {
		headers = append(headers, "ENFORCEMENT")
	} else {
		headers = append(headers, "ACTION")
	}
	if showObservation {
		headers = append(headers, "OBSERVATION")
	}
	if showLastReceipt {
		headers = append(headers, "LAST RECEIPT (UTC)")
	}
	headers = append(headers, "OVERRIDE UNTIL")

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(headers, "\t"))
	for _, r := range rows {
		consumedVal := parseExactBigInt(r.consumedExact, r.consumed)
		capVal := parseOptionalExactBigInt(r.capExact, r.cap)
		overrideCell := usageUnknownCell
		if r.overrideUntil != nil && !r.overrideUntil.IsZero() {
			overrideCell = clitime.Format(*r.overrideUntil, clitime.Minute)
		}
		scopeStr := formatBudgetScopeWithGroupName(r.scopeKind, r.scopeID, r.groupName, r.projectScopeID)
		if isGroupView {
			scopeStr = formatBudgetScope(r.scopeKind, r.scopeID, r.projectScopeID)
		}
		cells := []string{
			formatBudgetText(r.id),
			formatBudgetText(r.limitName),
			scopeStr,
			formatBudgetWindowWithElapsed(r.windowStartUTC, r.windowEndUTC, r.asOf, r.unit == "quota_millis"),
			formatBudgetConsumedCapExact(consumedVal, capVal, r.unit, r.coverage, r.saturated),
			formatBudgetPercentExact(consumedVal, capVal),
			formatBudgetRemaining(consumedVal, capVal, r.unit),
			formatBudgetText(r.state),
		}
		if showEnforcement {
			cells = append(cells, formatEnforcementCell(r.canBlock, capVal, r.tokenAction, r.overrideUntil, r.asOf))
		} else {
			cells = append(cells, formatBudgetText(r.tokenAction))
		}
		if showObservation {
			cells = append(cells, formatObservationCell(r.collectionComplete, r.observationStartedAt, r.hadGap))
		}
		if showLastReceipt {
			cells = append(cells, formatLastReceiptUTC(r.lastReceiptAt))
		}
		cells = append(cells, overrideCell)
		_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()

	// Unmetered calls notes (labeled as calls, never events).
	for _, r := range rows {
		if r.unmeteredCalls > 0 {
			callWord := "calls"
			if r.unmeteredCalls == 1 {
				callWord = "call"
			}
			_, _ = fmt.Fprintf(out, "\nNote: %s (%s) has %s unmetered %s lacking weighted token counts.\n",
				formatBudgetText(r.limitName),
				formatBudgetScopeWithGroupName(r.scopeKind, r.scopeID, r.groupName, r.projectScopeID),
				formatCommaInt(r.unmeteredCalls),
				callWord,
			)
		}
	}

	// Revision-grouped weighted contribution breakdowns (--explain).
	for _, r := range rows {
		if len(r.contributions) == 0 {
			continue
		}
		writeBudgetContributions(out, r)
	}

	writeBudgetFootnotes(out, hasCostBudget, hasPartialCost, hasPartialQuota, hasSaturated, hasStopAndPause)
}

func writeBudgetPacingSummary(out io.Writer, scopeKind string, rows []budgetDisplayRow, projectLabels map[string]string) {
	// Identify the tightest blocking weighted quota (notify-only / overridden /
	// non-blocking rows never constrain it).
	var (
		tightestRow *budgetDisplayRow
		tightestRem *big.Int
	)
	for i := range rows {
		r := &rows[i]
		if r.unit != "quota_millis" {
			continue
		}
		capVal := parseOptionalExactBigInt(r.capExact, r.cap)
		if !entryCanBlock(r.canBlock, capVal, r.tokenAction, r.overrideUntil, r.asOf) {
			continue
		}
		consumedVal := parseExactBigInt(r.consumedExact, r.consumed)
		rem := new(big.Int).Sub(capVal, consumedVal)
		if tightestRow == nil || rem.Cmp(tightestRem) < 0 {
			tightestRow = r
			tightestRem = rem
		}
	}

	// For personal views (/me or /users/{id}), find the personal user row
	// (preferring the same period as the tightest blocker, or weekly).
	var personalRow *budgetDisplayRow
	if scopeKind == "user" {
		wantPeriod := "week"
		if tightestRow != nil {
			if p := budgetWindowPeriodName(tightestRow.windowStartUTC, tightestRow.windowEndUTC); p != "" {
				wantPeriod = p
			}
		}
		for i := range rows {
			r := &rows[i]
			if r.unit != "quota_millis" || r.scopeKind != "user" {
				continue
			}
			capVal := parseOptionalExactBigInt(r.capExact, r.cap)
			if capVal == nil || capVal.Sign() <= 0 {
				continue
			}
			if personalRow == nil || budgetWindowPeriodName(r.windowStartUTC, r.windowEndUTC) == wantPeriod {
				personalRow = r
			}
		}
	}

	if personalRow != nil {
		consumedVal := parseExactBigInt(personalRow.consumedExact, personalRow.consumed)
		capVal := parseOptionalExactBigInt(personalRow.capExact, personalRow.cap)
		parts := []string{
			formatBudgetPercentExact(consumedVal, capVal) + " used",
		}
		if elapsedPct, ok := computeElapsedPercent(personalRow.windowStartUTC, personalRow.windowEndUTC, personalRow.asOf); ok {
			period := budgetWindowPeriodName(personalRow.windowStartUTC, personalRow.windowEndUTC)
			if period == "" {
				period = "window"
			}
			parts = append(parts, fmt.Sprintf("%d%% of %s elapsed", elapsedPct, period))
		}
		parts = append(parts, formatBudgetRemaining(consumedVal, capVal, personalRow.unit))

		if tightestRow != nil {
			if tightestRow != personalRow {
				tConsumed := parseExactBigInt(tightestRow.consumedExact, tightestRow.consumed)
				tCap := parseOptionalExactBigInt(tightestRow.capExact, tightestRow.cap)
				label := budgetRowLabel(*tightestRow, projectLabels)
				parts = append(parts, fmt.Sprintf("%s in %s (tightest blocking quota)", formatBudgetRemaining(tConsumed, tCap, tightestRow.unit), label))
			} else {
				parts[len(parts)-1] += " (tightest blocking quota)"
			}
		}
		_, _ = fmt.Fprintf(out, "Pacing:  %s\n", strings.Join(parts, " · "))
		return
	}

	if tightestRow != nil {
		tConsumed := parseExactBigInt(tightestRow.consumedExact, tightestRow.consumed)
		tCap := parseOptionalExactBigInt(tightestRow.capExact, tightestRow.cap)
		parts := []string{
			formatBudgetPercentExact(tConsumed, tCap) + " used",
		}
		if elapsedPct, ok := computeElapsedPercent(tightestRow.windowStartUTC, tightestRow.windowEndUTC, tightestRow.asOf); ok {
			period := budgetWindowPeriodName(tightestRow.windowStartUTC, tightestRow.windowEndUTC)
			if period == "" {
				period = "window"
			}
			parts = append(parts, fmt.Sprintf("%d%% of %s elapsed", elapsedPct, period))
		}
		parts = append(parts, formatBudgetRemaining(tConsumed, tCap, tightestRow.unit))
		label := budgetRowLabel(*tightestRow, projectLabels)
		_, _ = fmt.Fprintf(out, "Pacing:  %s (%s — tightest blocking quota)\n", strings.Join(parts, " · "), label)
	}
}

func budgetRowLabel(r budgetDisplayRow, projectLabels map[string]string) string {
	switch r.scopeKind {
	case "group":
		if r.groupName != "" {
			if r.projectScopeID != "" {
				pLabel := r.projectScopeID
				if l := projectLabels[r.projectScopeID]; l != "" {
					pLabel = l
				}
				return fmt.Sprintf("%s (%s)", r.groupName, pLabel)
			}
			return r.groupName
		}
		return r.scopeID
	case "project":
		if l := projectLabels[r.scopeID]; l != "" {
			return l
		}
		return r.scopeID
	case "user_project":
		pLabel := r.projectScopeID
		if pLabel == "" {
			pLabel = r.scopeID
		}
		if l := projectLabels[pLabel]; l != "" {
			pLabel = l
		}
		return "user in " + pLabel
	case "user":
		return "personal"
	case "agent":
		return "agent " + r.scopeID
	default:
		if r.scopeID != "" {
			return r.scopeID
		}
		return r.limitName
	}
}

func writeBudgetContributions(out io.Writer, r budgetDisplayRow) {
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintf(out, "Contribution breakdown (%s, %s):\n",
		formatBudgetText(r.limitName),
		formatBudgetScopeWithGroupName(r.scopeKind, r.scopeID, r.groupName, r.projectScopeID),
	)
	for _, c := range r.contributions {
		eff := usageUnknownCell
		if !c.EffectiveFrom.IsZero() {
			eff = c.EffectiveFrom.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(out, "  Revision %d (effective %s):\n", c.Revision, eff)
		_, _ = fmt.Fprintf(out, "    Weights: input=%s  output=%s  cache_read=%s  cache_write=%s\n",
			formatBudgetText(c.Weights.Input),
			formatBudgetText(c.Weights.Output),
			formatBudgetText(c.Weights.CacheRead),
			formatBudgetText(c.Weights.CacheWrite),
		)

		ctw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(ctw, "    BUCKET\tRAW\tWEIGHT\tWEIGHTED (units)")
		writeContributionBucket := func(name string, raw *int64, weight string, exactStr string, fallback int64) {
			rawCell := "unknown"
			if raw != nil {
				rawCell = formatCommaInt(*raw)
			}
			var exactPtr *string
			if strings.TrimSpace(exactStr) != "" {
				exactPtr = &exactStr
			}
			wVal := parseExactBigInt(exactPtr, fallback)
			_, _ = fmt.Fprintf(ctw, "    %s\t%s\t%s\t%s\n", name, rawCell, formatBudgetText(weight), formatQuotaUnitsExact(wVal))
		}
		var exIn, exOut, exCR, exCW string
		if c.WeightedMillisExact != nil {
			exIn = c.WeightedMillisExact.Input
			exOut = c.WeightedMillisExact.Output
			exCR = c.WeightedMillisExact.CacheRead
			exCW = c.WeightedMillisExact.CacheWrite
		}
		writeContributionBucket("input", c.Raw.Input, c.Weights.Input, exIn, c.WeightedMillis.Input)
		writeContributionBucket("output", c.Raw.Output, c.Weights.Output, exOut, c.WeightedMillis.Output)
		writeContributionBucket("cache_read", c.Raw.CacheRead, c.Weights.CacheRead, exCR, c.WeightedMillis.CacheRead)
		writeContributionBucket("cache_write", c.Raw.CacheWrite, c.Weights.CacheWrite, exCW, c.WeightedMillis.CacheWrite)
		_ = ctw.Flush()

		var subExactPtr *string
		if strings.TrimSpace(c.SubtotalExact) != "" {
			subExactPtr = &c.SubtotalExact
		}
		subVal := parseExactBigInt(subExactPtr, c.SubtotalMillis)
		callWord := "calls"
		if c.UnmeteredCalls == 1 {
			callWord = "call"
		}
		satNote := ""
		if c.Saturated {
			satNote = " [saturated]"
		}
		_, _ = fmt.Fprintf(out, "    Subtotal: %s units (%s events, %s unmetered %s, %s excluded anomalies)%s\n",
			formatQuotaUnitsExact(subVal),
			formatCommaInt(c.EventCount),
			formatCommaInt(c.UnmeteredCalls),
			callWord,
			formatCommaInt(c.ExcludedAnomalies),
			satNote,
		)
	}
}

func writeBudgetFootnotes(out io.Writer, hasCostBudget, hasPartialCost, hasPartialQuota, hasSaturated, hasStopAndPause bool) {
	if !hasCostBudget && !hasPartialCost && !hasPartialQuota && !hasSaturated && !hasStopAndPause {
		return
	}
	_, _ = fmt.Fprintln(out)
	if hasPartialCost {
		_, _ = fmt.Fprintln(out, "* partial: estimated cost reflects priced events only; some events in the window were unpriced or unmetered")
	}
	if hasPartialQuota {
		_, _ = fmt.Fprintln(out, "* partial: some calls in the window had unknown token buckets or unmetered calls")
	}
	if hasSaturated {
		_, _ = fmt.Fprintln(out, "+ saturated: weighted total reached the int64 saturation ceiling")
	}
	if hasCostBudget {
		_, _ = fmt.Fprintln(out, "Note: USD cost budgets use estimated costs.")
	}
	if hasStopAndPause {
		_, _ = fmt.Fprintln(out, "Note: stop_and_pause performs a graceful stop (loses in-memory state after grace); suspend_and_pause performs a resumable suspend; pause_new pauses new launches only.")
	}
}

func writeQuotaInterventionsSection(out io.Writer, interventions []hubclient.QuotaInterventionView) {
	if len(interventions) == 0 {
		return
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Interventions:")
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "RUN\tGEN\tACTION\tSTATUS\tDUE AT\tREASON\tRULES")
	hasStopAndPause := false
	for _, iv := range interventions {
		if iv.Action == "stop_and_pause" {
			hasStopAndPause = true
		}
		genCell := usageUnknownCell
		if iv.Generation > 0 {
			genCell = strconv.Itoa(iv.Generation)
		}
		dueCell := usageUnknownCell
		if iv.Status == "pending" && !iv.DueAt.IsZero() {
			dueCell = formatInterventionTimestamp(iv.DueAt)
		}
		reasonCell := formatBudgetText(iv.Reason)
		rulesCell := formatInterventionRules(iv.Rules, iv.HasHiddenRules, iv.HiddenRuleCount)
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatBudgetText(iv.RunID),
			genCell,
			formatInterventionAction(iv.Action),
			formatBudgetText(iv.Status),
			dueCell,
			reasonCell,
			rulesCell,
		)
	}
	_ = tw.Flush()
	if hasStopAndPause {
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "Note: stop_and_pause performs a graceful stop (loses in-memory state after the notice grace period); suspend_and_pause performs a resumable suspend and never escalates to a stop.")
	}
}

func formatInterventionAction(action string) string {
	switch strings.TrimSpace(action) {
	case "stop_and_pause":
		return "stop_and_pause (graceful stop)"
	case "suspend_and_pause":
		return "suspend_and_pause (resumable suspend)"
	case "pause_new":
		return "pause_new (pause new launches)"
	case "notify_only":
		return "notify_only"
	default:
		return formatBudgetText(action)
	}
}

func formatInterventionTimestamp(ts time.Time) string {
	local := clitime.Format(ts, clitime.Minute)
	if clitime.Zone() != time.UTC && !strings.HasSuffix(local, " UTC") {
		return fmt.Sprintf("%s [%s]", local, ts.UTC().Format(time.RFC3339))
	}
	return local
}

func formatInterventionRules(rules []hubclient.QuotaInterventionRuleView, hasHidden bool, hiddenCount int) string {
	parts := make([]string, 0, len(rules)+1)
	for _, r := range rules {
		name := strings.TrimSpace(r.LimitName)
		if name == "" || name == "hidden" {
			continue
		}
		scope := formatBudgetScope(r.ScopeKind, r.ScopeID, r.ProjectScopeID)
		if scope != "" && scope != usageUnknownCell {
			parts = append(parts, fmt.Sprintf("%s (%s)", name, scope))
		} else {
			parts = append(parts, name)
		}
	}
	if hasHidden || hiddenCount > 0 {
		n := hiddenCount
		if n <= 0 {
			n = 1
		}
		noun := "rule"
		if n != 1 {
			noun = "rules"
		}
		parts = append(parts, fmt.Sprintf("+%d hidden %s", n, noun))
	}
	if len(parts) == 0 {
		return usageUnknownCell
	}
	return strings.Join(parts, ", ")
}

func writeUsageBudgetOverrideResult(out io.Writer, entry *hubclient.UsageBudgetEntry, cleared bool) {
	if entry == nil {
		return
	}
	if cleared {
		_, _ = fmt.Fprintf(out, "Cleared override on budget %s (%s).\n", entry.ID, entry.LimitName)
	} else if entry.OverrideUntil != nil {
		_, _ = fmt.Fprintf(out, "Set override on budget %s (%s) until %s.\n", entry.ID, entry.LimitName, clitime.Format(*entry.OverrideUntil, clitime.Minute))
	} else {
		_, _ = fmt.Fprintf(out, "Updated budget %s (%s).\n", entry.ID, entry.LimitName)
	}
	_, _ = fmt.Fprintf(out, "State:         %s\n", formatBudgetText(entry.State))
	consumedVal := parseExactBigInt(entry.ConsumedExact, entry.Consumed)
	capVal := parseOptionalExactBigInt(entry.CapExact, entry.Cap)
	_, _ = fmt.Fprintf(out, "Consumed/Cap:  %s\n", formatBudgetConsumedCapExact(consumedVal, capVal, entry.Unit, entry.Coverage, entry.Saturated))
	_, _ = fmt.Fprintf(out, "State version: %d\n", entry.StateVersion)
}

func formatBudgetText(s string) string {
	if strings.TrimSpace(s) == "" {
		return usageUnknownCell
	}
	return s
}

func formatBudgetScope(scopeKind, scopeID, projectScopeID string) string {
	if scopeKind == "" {
		return usageUnknownCell
	}
	if projectScopeID != "" {
		return fmt.Sprintf("%s:%s (%s)", scopeKind, scopeID, projectScopeID)
	}
	if scopeID != "" {
		return fmt.Sprintf("%s:%s", scopeKind, scopeID)
	}
	return scopeKind
}

func formatBudgetScopeWithGroupName(scopeKind, scopeID, groupName, projectScopeID string) string {
	if scopeKind == "group" && strings.TrimSpace(groupName) != "" {
		if projectScopeID != "" {
			return fmt.Sprintf("group:%s [%s] (%s)", groupName, scopeID, projectScopeID)
		}
		if scopeID != "" {
			return fmt.Sprintf("group:%s [%s]", groupName, scopeID)
		}
		return "group:" + groupName
	}
	return formatBudgetScope(scopeKind, scopeID, projectScopeID)
}

func budgetWindowPeriodName(start, end time.Time) string {
	if start.IsZero() || end.IsZero() {
		return ""
	}
	if end.Sub(start) == 24*time.Hour {
		return "day"
	}
	su := start.UTC()
	if su.Weekday() == time.Monday && su.Hour() == 0 && su.Minute() == 0 && su.Second() == 0 && end.UTC().Equal(su.AddDate(0, 0, 7)) {
		return "week"
	}
	if su.Day() == 1 && su.Hour() == 0 && su.Minute() == 0 && su.Second() == 0 && end.UTC().Equal(su.AddDate(0, 1, 0)) {
		return "month"
	}
	return ""
}

func formatBudgetWindow(start, end time.Time) string {
	return formatBudgetWindowWithElapsed(start, end, time.Time{}, false)
}

func formatBudgetWindowWithElapsed(start, end, asOf time.Time, includeElapsed bool) string {
	if start.IsZero() && end.IsZero() {
		return usageUnknownCell
	}
	localEnd := clitime.Format(end, clitime.Minute)
	utcSuffix := ""
	if !end.IsZero() && clitime.Zone() != time.UTC && !strings.HasSuffix(localEnd, " UTC") {
		utcSuffix = fmt.Sprintf(" [%s]", end.UTC().Format(time.RFC3339))
	}
	elapsedSuffix := ""
	if includeElapsed {
		if pct, ok := computeElapsedPercent(start, end, asOf); ok {
			elapsedSuffix = fmt.Sprintf(" (%d%% elapsed)", pct)
		}
	}
	if period := budgetWindowPeriodName(start, end); period != "" {
		return fmt.Sprintf("%s (ends %s)%s%s", period, localEnd, utcSuffix, elapsedSuffix)
	}
	return fmt.Sprintf("%s .. %s%s%s", clitime.Format(start, clitime.Minute), localEnd, utcSuffix, elapsedSuffix)
}

func computeElapsedPercent(start, end, asOf time.Time) (int, bool) {
	if start.IsZero() || end.IsZero() || !end.After(start) || asOf.IsZero() {
		return 0, false
	}
	total := end.Sub(start)
	elapsed := asOf.Sub(start)
	if elapsed <= 0 {
		return 0, true
	}
	if elapsed >= total {
		return 100, true
	}
	num := new(big.Int).Mul(big.NewInt(int64(elapsed)), big.NewInt(100))
	pct := new(big.Int).Quo(num, big.NewInt(int64(total)))
	return int(pct.Int64()), true
}

func parseExactBigInt(exact *string, fallback int64) *big.Int {
	if exact != nil {
		if s := strings.TrimSpace(*exact); s != "" {
			if v, ok := new(big.Int).SetString(s, 10); ok {
				return v
			}
		}
	}
	return big.NewInt(fallback)
}

func parseOptionalExactBigInt(exact *string, fallback *int64) *big.Int {
	if exact != nil {
		if s := strings.TrimSpace(*exact); s != "" {
			if v, ok := new(big.Int).SetString(s, 10); ok {
				if v.Sign() <= 0 {
					return nil
				}
				return v
			}
		}
	}
	if fallback == nil || *fallback <= 0 {
		return nil
	}
	return big.NewInt(*fallback)
}

func formatCommaBigInt(n *big.Int) string {
	if n == nil {
		return "0"
	}
	neg := n.Sign() < 0
	s := new(big.Int).Abs(n).String()
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatQuotaUnitsExact(millis *big.Int) string {
	if millis == nil {
		return "0"
	}
	neg := millis.Sign() < 0
	abs := new(big.Int).Abs(millis)
	thousand := big.NewInt(1000)
	whole, frac := new(big.Int).QuoRem(abs, thousand, new(big.Int))
	prefix := ""
	if neg {
		prefix = "-"
	}
	if frac.Sign() == 0 {
		return prefix + formatCommaBigInt(whole)
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%03d", frac.Int64()), "0")
	return fmt.Sprintf("%s%s.%s", prefix, formatCommaBigInt(whole), fracStr)
}

func formatQuotaUnits(millis int64) string {
	return formatQuotaUnitsExact(big.NewInt(millis))
}

func formatBudgetAmount(val *big.Int, unit string) string {
	if val == nil {
		val = big.NewInt(0)
	}
	switch unit {
	case "usd_micros":
		if val.IsInt64() {
			return pricing.FormatUSDMicros(val.Int64())
		}
		if val.Sign() < 0 {
			return pricing.FormatUSDMicros(math.MinInt64)
		}
		return pricing.FormatUSDMicros(math.MaxInt64)
	case "quota_millis":
		return formatQuotaUnitsExact(val)
	default:
		return formatCommaBigInt(val)
	}
}

func formatBudgetConsumedCapExact(consumed, capVal *big.Int, unit, coverage string, saturated bool) string {
	satSuffix := ""
	if saturated {
		satSuffix = "+"
	}
	if unit == "usd_micros" {
		consumedStr := formatBudgetAmount(consumed, unit)
		if coverage == "partial" {
			consumedStr += "*"
		}
		consumedStr += satSuffix
		capStr := "unlimited"
		if capVal != nil && capVal.Sign() > 0 {
			capStr = formatBudgetAmount(capVal, unit)
		}
		return fmt.Sprintf("%s / %s", consumedStr, capStr)
	}
	if unit == "quota_millis" {
		consumedStr := formatQuotaUnitsExact(consumed)
		if coverage == "partial" {
			consumedStr += "*"
		}
		consumedStr += satSuffix
		if capVal == nil || capVal.Sign() <= 0 {
			return fmt.Sprintf("%s units / unlimited", consumedStr)
		}
		return fmt.Sprintf("%s / %s units", consumedStr, formatQuotaUnitsExact(capVal))
	}
	if capVal == nil || capVal.Sign() <= 0 {
		return fmt.Sprintf("%s%s / unlimited", formatCommaBigInt(consumed), satSuffix)
	}
	return fmt.Sprintf("%s%s / %s", formatCommaBigInt(consumed), satSuffix, formatCommaBigInt(capVal))
}

func formatBudgetConsumedCap(consumed int64, capPtr *int64, unit, coverage string) string {
	return formatBudgetConsumedCapExact(big.NewInt(consumed), parseOptionalExactBigInt(nil, capPtr), unit, coverage, false)
}

// formatBudgetPercentExact computes the floor-below-threshold integer percentage
// (496/1000 -> 49%, 999/1000 -> 99%, 1000/1000 -> 100%) using exact big.Int
// arithmetic so values never round up across 50%/80%/100% thresholds.
func formatBudgetPercentExact(consumed, capVal *big.Int) string {
	if capVal == nil || capVal.Sign() <= 0 {
		return usageUnknownCell
	}
	if consumed == nil || consumed.Sign() <= 0 {
		return "0%"
	}
	num := new(big.Int).Mul(consumed, big.NewInt(100))
	pct := new(big.Int).Quo(num, capVal)
	return pct.String() + "%"
}

func formatBudgetRemaining(consumed, capVal *big.Int, unit string) string {
	if capVal == nil || capVal.Sign() <= 0 {
		return "unlimited"
	}
	if consumed == nil {
		consumed = big.NewInt(0)
	}
	diff := new(big.Int).Sub(capVal, consumed)
	if diff.Sign() >= 0 {
		return fmt.Sprintf("%s left", formatBudgetAmount(diff, unit))
	}
	return fmt.Sprintf("%s over", formatBudgetAmount(new(big.Int).Abs(diff), unit))
}

func entryCanBlock(canBlock *bool, capVal *big.Int, tokenAction string, overrideUntil *time.Time, asOf time.Time) bool {
	if canBlock != nil {
		return *canBlock
	}
	if capVal == nil || capVal.Sign() <= 0 {
		return false
	}
	if tokenAction != "pause_new" && tokenAction != "suspend_and_pause" && tokenAction != "stop_and_pause" {
		return false
	}
	if overrideUntil != nil && !overrideUntil.IsZero() && !asOf.IsZero() && overrideUntil.After(asOf) {
		return false
	}
	return true
}

func formatEnforcementCell(canBlock *bool, capVal *big.Int, tokenAction string, overrideUntil *time.Time, asOf time.Time) string {
	action := formatBudgetText(tokenAction)
	if overrideUntil != nil && !overrideUntil.IsZero() && !asOf.IsZero() && overrideUntil.After(asOf) {
		return fmt.Sprintf("overridden (%s)", action)
	}
	if canBlock != nil {
		if *canBlock {
			return fmt.Sprintf("can block (%s)", action)
		}
		return fmt.Sprintf("no block (%s)", action)
	}
	if capVal != nil && capVal.Sign() > 0 && (tokenAction == "pause_new" || tokenAction == "suspend_and_pause" || tokenAction == "stop_and_pause") {
		return fmt.Sprintf("can block (%s)", action)
	}
	return action
}

func formatObservationCell(collectionComplete *bool, observationStartedAt *time.Time, hadGap bool) string {
	if collectionComplete == nil && (observationStartedAt == nil || observationStartedAt.IsZero()) && !hadGap {
		return usageUnknownCell
	}
	if collectionComplete != nil && !*collectionComplete {
		s := "Collecting usage"
		if observationStartedAt != nil && !observationStartedAt.IsZero() {
			s += fmt.Sprintf(" (since %s)", observationStartedAt.UTC().Format(time.RFC3339))
		}
		if hadGap {
			s += " [prior gap]"
		}
		return s
	}
	if hadGap {
		return "complete [prior gap]"
	}
	return "complete"
}

func formatLastReceiptUTC(t *time.Time) string {
	if t == nil || t.IsZero() {
		return usageUnknownCell
	}
	return t.UTC().Format(time.RFC3339)
}

func formatGroupBudgetMember(m hubclient.GroupBudgetMemberView) string {
	switch {
	case m.DisplayName != "" && m.Email != "":
		return fmt.Sprintf("%s <%s>", m.DisplayName, m.Email)
	case m.Email != "":
		return m.Email
	case m.DisplayName != "":
		return m.DisplayName
	case m.UserID != "":
		return m.UserID
	default:
		return usageUnknownCell
	}
}
