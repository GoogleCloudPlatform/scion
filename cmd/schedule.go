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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const (
	defaultExecTimeoutSeconds     = 60
	defaultScheduleRunWaitTimeout = 2 * time.Minute
	scheduleListExcerptMaxRunes   = 48
)

var (
	scheduleRunInitialPollDelay = 250 * time.Millisecond
	scheduleRunPollInterval     = 500 * time.Millisecond
)

// Schedule command flags
var (
	scheduleType          string
	scheduleStatus        string
	scheduleIn            string
	scheduleAt            string
	scheduleAgent         string
	scheduleMessage       string
	scheduleInterrupt     bool
	scheduleWake          bool
	scheduleTimeout       string
	scheduleCaptureOutput string
	scheduleName          string
	scheduleCron          string
	scheduleTimeZone      string
	scheduleListType      string // "events", "recurring", "all"
	scheduleListAgent     string
	scheduleListLimit     = 50
	scheduleListAll       bool
)

// scheduleCmd is the top-level command group for schedule management.
var scheduleCmd = &cobra.Command{
	Use:   "schedule",
	Short: "Manage scheduled events",
	Long:  `List, inspect, create, and cancel scheduled events for the current project.`,
}

// scheduleListCmd lists scheduled events for the current project.
var scheduleListCmd = &cobra.Command{
	Use:   "list",
	Short: "List scheduled events",
	Long:  `List scheduled events and recurring schedules for the current project. When called as an agent, only schedules and events held by the calling agent are shown.`,
	RunE:  runScheduleList,
}

// scheduleGetCmd shows details of a specific scheduled event.
var scheduleGetCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Get details of a scheduled event",
	Args:  cobra.ExactArgs(1),
	RunE:  runScheduleGet,
}

// scheduleEventsCmd groups scheduled-event subcommands.
var scheduleEventsCmd = &cobra.Command{
	Use:   "events",
	Short: "Inspect scheduled events",
}

// scheduleEventsOutputCmd retrieves captured output of an exec scheduled event.
var scheduleEventsOutputCmd = &cobra.Command{
	Use:   "output <event-id>",
	Short: "Fetch captured output of an exec scheduled event",
	Long: `Fetch the bounded captured output of an exec scheduled event whose captureOutput
was set to "json" or "tail". Requires live attach permission on the target agent.

Prints pretty-printed JSON for json mode or raw text for tail mode; pass --json
for the full response envelope.`,
	Args: cobra.ExactArgs(1),
	RunE: runScheduleEventsOutput,
}

// scheduleCancelCmd cancels a pending scheduled event.
var scheduleCancelCmd = &cobra.Command{
	Use:   "cancel <id-or-name>",
	Short: "Cancel a pending scheduled event",
	Long:  `Cancel a pending one-shot scheduled event by ID, unique ID prefix, or unique event name.`,
	Args:  cobra.ExactArgs(1),
	RunE:  runScheduleCancel,
}

// scheduleCreateCmd creates a new one-shot scheduled event.
var scheduleCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a one-shot scheduled event",
	Long: `Create a one-shot scheduled event. Requires timing (--in or --at) and --agent (when run inside an agent, --agent defaults to the calling agent).
Pass --name to attach an optional label that appears in 'scion schedule list' and can be used with 'scion schedule cancel <name>'.

For message events (default --type message), pass --message (and optionally --interrupt or --wake).
For exec events (--type exec), pass the command argv after '--' (and optionally --timeout, default 60s, max 60m, or --wake).

Examples:
  # Send a message in 15 minutes
  scion schedule create --name "ci-check" --agent lead --in 15m --message "Recheck CI status"

  # Run a command directly in an agent container in 10 minutes
  scion schedule create --type exec --agent worker --in 10m --timeout 60s -- /usr/local/bin/check-queue`,
	Args: scheduleCreateArgs,
	RunE: runScheduleCreate,
}

// scheduleCreateRecurringCmd creates a new recurring schedule.
var scheduleCreateRecurringCmd = &cobra.Command{
	Use:   "create-recurring",
	Short: "Create a recurring schedule",
	Long: `Create a recurring schedule with a cron expression. Requires --name, --cron, and --agent.

For message schedules (default --type message), pass --message (and optionally --interrupt or --wake).
For exec schedules (--type exec), pass the command argv after '--' (and optionally --timeout, default 60s, max 60m, or --wake).

The cron expression is evaluated in the zone given by --time-zone, an IANA
name such as America/Los_Angeles; without it the expression is evaluated in
UTC. A zoned schedule keeps its local time across daylight saving changes: a
local time skipped when the clocks go forward runs once at the change, and a
local time repeated when the clocks go back runs once, at its first
occurrence. Next run times are reported in the display zone (see --tz).
Zone prefixes in the expression (CRON_TZ=, TZ=) are not supported.

Examples:
  # 14:00 UTC on weekdays
  scion schedule create-recurring --name standup --cron "0 14 * * 1-5" --agent lead --message "standup"

  # 07:00 Pacific time every day, across daylight saving changes
  scion schedule create-recurring --name digest --cron "0 7 * * *" --time-zone America/Los_Angeles --agent lead --message "digest"

  # Run a command directly in an agent container every 15 minutes
  scion schedule create-recurring --name check-queue --cron "*/15 * * * *" --type exec --agent worker --timeout 60s -- /usr/local/bin/check-queue`,
	RunE: runScheduleCreateRecurring,
}

// schedulePauseCmd pauses an active recurring schedule.
var schedulePauseCmd = &cobra.Command{
	Use:   "pause <id>",
	Short: "Pause a recurring schedule",
	Args:  cobra.ExactArgs(1),
	RunE:  runSchedulePause,
}

// scheduleResumeCmd resumes a paused recurring schedule.
var scheduleResumeCmd = &cobra.Command{
	Use:   "resume <id>",
	Short: "Resume a paused recurring schedule",
	Args:  cobra.ExactArgs(1),
	RunE:  runScheduleResume,
}

// scheduleRunCmd triggers a recurring schedule once immediately.
var scheduleRunCmd = &cobra.Command{
	Use:   "run <id>",
	Short: "Trigger a recurring schedule immediately",
	Long: `Trigger a recurring schedule once immediately without changing its cron timing or status.

Records a manual run in the schedule's execution history under the caller's live
authority. For exec schedules, waits for the run to complete and prints its status
and, when output capture is enabled and the caller has attach permission, the
captured output.`,
	Args: cobra.ExactArgs(1),
	RunE: runScheduleRun,
}

// scheduleDeleteCmd deletes a recurring schedule.
var scheduleDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a recurring schedule",
	Args:  cobra.ExactArgs(1),
	RunE:  runScheduleDelete,
}

// scheduleHistoryCmd shows execution history for a schedule.
var scheduleHistoryCmd = &cobra.Command{
	Use:   "history [id]",
	Short: "View execution history for a schedule",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runScheduleHistory,
}

// isCallerScopedScheduleView reports whether the schedule view is filtered to
// rows held by the calling agent. It prefers the Hub's authoritative Scope
// marker on list responses and falls back to CredentialKindAgentToken when
// talking to an older Hub or when no list call ran.
func isCallerScopedScheduleView(hubCtx *HubContext, events *hubclient.ListScheduledEventsResponse, schedules *hubclient.ListSchedulesResponse) bool {
	if events != nil && events.Scope == hubclient.ScheduleListScopeCaller {
		return true
	}
	if schedules != nil && schedules.Scope == hubclient.ScheduleListScopeCaller {
		return true
	}
	return hubCtx != nil && hubCtx.CredentialKind == hubsync.CredentialKindAgentToken
}

// wrapScheduleHubError wraps a Hub client error and, when the caller uses an
// agent token against an older Hub that returned a generic 404/403/409 body,
// appends a content-free caller-scope hint without duplicating hints already
// supplied by newer Hubs.
func wrapScheduleHubError(hubCtx *HubContext, err error) error {
	if isCallerScopedScheduleView(hubCtx, nil, nil) {
		switch {
		case apiclient.IsConflictError(err) && !strings.Contains(err.Error(), "scion schedule list"):
			return wrapHubError(fmt.Errorf("%w (if this schedule name does not appear in 'scion schedule list', it is held by another principal and not visible to this agent)", err))
		case apiclient.IsNotFoundError(err) && !strings.Contains(err.Error(), "hidden from agent lists"):
			return wrapHubError(fmt.Errorf("%w (schedules and events held by another principal are hidden from agent lists and return 403 by ID)", err))
		case apiclient.IsForbiddenError(err) && strings.Contains(err.Error(), "Insufficient permissions"):
			return wrapHubError(fmt.Errorf("%w (agent callers can only access schedules and events they hold)", err))
		}
	}
	return wrapHubError(err)
}

var (
	errSchedulePrefixNotFound  = errors.New("schedule prefix not found")
	errSchedulePrefixAmbiguous = errors.New("ambiguous ID prefix")
)

type schedulePrefixError struct {
	sentinel error
	msg      string
}

func (e *schedulePrefixError) Error() string { return e.msg }
func (e *schedulePrefixError) Unwrap() error { return e.sentinel }

// resolveScheduleID resolves a potentially truncated schedule/event ID to its full UUID.
// If the input is already a valid full UUID, it is returned as-is with an empty resourceType.
// Otherwise, it lists schedules and/or events and finds a unique prefix match.
// The targetType parameter controls which resources are searched:
//   - "" (empty) — search both events and schedules
//   - "event" — search only scheduled events
//   - "schedule" — search only recurring schedules
//
// Returns (fullID, resourceType, error) where resourceType is "schedule" or "event".
func resolveScheduleID(ctx context.Context, hubCtx *HubContext, projectID, prefix, targetType string) (string, string, error) {
	if prefix == "" {
		return "", "", fmt.Errorf("schedule/event ID is required")
	}

	if uuid.Validate(prefix) == nil {
		return prefix, "", nil
	}

	type match struct {
		id           string
		resourceType string
	}
	var (
		matches   []match
		evtResp   *hubclient.ListScheduledEventsResponse
		schedResp *hubclient.ListSchedulesResponse
	)

	// List one-shot events when targeting events or both
	if targetType == "" || targetType == "event" {
		var err error
		evtResp, err = hubCtx.Client.ScheduledEvents(projectID).List(ctx, nil)
		if err != nil {
			return "", "", fmt.Errorf("failed to list scheduled events for prefix resolution: %w", err)
		}
		for _, evt := range evtResp.Events {
			if strings.HasPrefix(evt.ID, prefix) {
				matches = append(matches, match{id: evt.ID, resourceType: "event"})
			}
		}
	}

	// List recurring schedules when targeting schedules or both
	if targetType == "" || targetType == "schedule" {
		var err error
		schedResp, err = hubCtx.Client.Schedules(projectID).List(ctx, nil)
		if err != nil {
			return "", "", fmt.Errorf("failed to list schedules for prefix resolution: %w", err)
		}
		for _, sched := range schedResp.Schedules {
			if strings.HasPrefix(sched.ID, prefix) {
				matches = append(matches, match{id: sched.ID, resourceType: "schedule"})
			}
		}
	}

	switch len(matches) {
	case 0:
		if isCallerScopedScheduleView(hubCtx, evtResp, schedResp) {
			resourceLabel := "schedule or event"
			switch targetType {
			case "schedule":
				resourceLabel = "recurring schedule"
			case "event":
				resourceLabel = "scheduled event"
			}
			return "", "", &schedulePrefixError{
				sentinel: errSchedulePrefixNotFound,
				msg: fmt.Sprintf(
					"no %s held by this agent found with ID prefix %q (agent callers only see schedules and events they hold; schedules held by another principal are not visible, and commands take an ID or ID prefix rather than a schedule name)",
					resourceLabel, prefix),
			}
		}
		return "", "", &schedulePrefixError{
			sentinel: errSchedulePrefixNotFound,
			msg:      fmt.Sprintf("no schedule or event found with ID prefix %q", prefix),
		}
	case 1:
		return matches[0].id, matches[0].resourceType, nil
	default:
		ids := make([]string, len(matches))
		for i, m := range matches {
			ids[i] = m.id
		}
		return "", "", &schedulePrefixError{
			sentinel: errSchedulePrefixAmbiguous,
			msg:      fmt.Sprintf("ambiguous ID prefix %q matches %d resources: %s", prefix, len(matches), strings.Join(ids, ", ")),
		}
	}
}

func scheduleHubContext() (*HubContext, string, context.Context, context.CancelFunc, error) {
	return scheduleHubContextWithTimeout(defaultListTimeout)
}

func scheduleHubContextWithTimeout(timeout time.Duration) (*HubContext, string, context.Context, context.CancelFunc, error) {
	hubCtx, err := requireHub(projectPath)
	if err != nil {
		return nil, "", nil, nil, err
	}
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return nil, "", nil, nil, wrapHubError(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	return hubCtx, projectID, ctx, cancel, nil
}

func runScheduleList(cmd *cobra.Command, args []string) error {
	if err := validateListLimitFlags(cmd, scheduleListLimit, scheduleListAll, "limit", "all"); err != nil {
		return err
	}

	timeout := defaultListTimeout
	if scheduleListAll || strings.TrimSpace(scheduleListAgent) != "" {
		timeout = allPagesTimeout
	}
	hubCtx, projectID, ctx, cancel, err := scheduleHubContextWithTimeout(timeout)
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleListViaHub(ctx, hubCtx, projectID)
}

func scheduleListViaHub(ctx context.Context, hubCtx *HubContext, projectID string) error {
	showEvents := scheduleListType == "" || scheduleListType == "all" || scheduleListType == "events"
	showRecurring := scheduleListType == "" || scheduleListType == "all" || scheduleListType == "recurring"
	agentFilter := strings.TrimSpace(scheduleListAgent)
	fetchAll := scheduleListAll || agentFilter != ""

	limit := scheduleListLimit
	if !scheduleListAll && limit <= 0 {
		limit = 50
	}

	type scheduleEventsListJSON struct {
		*hubclient.ListScheduledEventsResponse
		Truncated bool `json:"truncated"`
	}
	type schedulesListJSON struct {
		*hubclient.ListSchedulesResponse
		Truncated bool `json:"truncated"`
	}
	type listOutput struct {
		Scope     string                  `json:"scope,omitempty"`
		Events    *scheduleEventsListJSON `json:"events,omitempty"`
		Schedules *schedulesListJSON      `json:"schedules,omitempty"`
	}
	output := listOutput{}

	var (
		eventsResp    *hubclient.ListScheduledEventsResponse
		schedulesResp *hubclient.ListSchedulesResponse
		eventsRes     listPageResult[hubclient.ScheduledEvent]
		schedulesRes  listPageResult[hubclient.Schedule]
	)

	if showEvents {
		var scope string
		var serverTime time.Time
		var err error
		eventsRes, err = fetchListPages(ctx, limit, fetchAll, 200, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.ScheduledEvent, string, int, error) {
			opts := &hubclient.ListScheduledEventsOptions{
				Page: apiclient.PageOptions{
					Limit:  pageLimit,
					Cursor: cursor,
				},
			}
			if scheduleStatus != "" {
				opts.Status = scheduleStatus
			}
			if scheduleType != "" {
				opts.EventType = scheduleType
			}
			resp, err := hubCtx.Client.ScheduledEvents(projectID).List(ctx, opts)
			if err != nil {
				return nil, "", 0, err
			}
			if resp.Scope != "" {
				scope = resp.Scope
			}
			if !resp.ServerTime.IsZero() {
				serverTime = resp.ServerTime
			}
			if agentFilter == "" {
				return resp.Events, resp.NextCursor, resp.TotalCount, nil
			}
			filtered := make([]hubclient.ScheduledEvent, 0, len(resp.Events))
			for _, evt := range resp.Events {
				if schedulePayloadMatchesAgent(evt.Payload, agentFilter) {
					filtered = append(filtered, evt)
				}
			}
			return filtered, resp.NextCursor, 0, nil
		})
		if err != nil {
			return wrapHubError(fmt.Errorf("failed to list scheduled events: %w", err))
		}
		if agentFilter != "" {
			totalMatched := len(eventsRes.Items)
			if !scheduleListAll && totalMatched > limit {
				eventsRes.Items = eventsRes.Items[:limit]
				eventsRes.Truncated = true
				eventsRes.TotalCount = totalMatched
				eventsRes.NextCursor = ""
			} else {
				eventsRes.Truncated = false
				eventsRes.TotalCount = totalMatched
			}
		}
		eventsResp = &hubclient.ListScheduledEventsResponse{
			Scope:      scope,
			Events:     eventsRes.Items,
			NextCursor: eventsRes.NextCursor,
			TotalCount: eventsRes.TotalCount,
			ServerTime: serverTime,
		}
		output.Events = &scheduleEventsListJSON{
			ListScheduledEventsResponse: eventsResp,
			Truncated:                   eventsRes.Truncated,
		}
	}

	if showRecurring {
		var scope string
		var serverTime time.Time
		var err error
		schedulesRes, err = fetchListPages(ctx, limit, fetchAll, 200, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.Schedule, string, int, error) {
			opts := &hubclient.ListSchedulesOptions{
				Page: apiclient.PageOptions{
					Limit:  pageLimit,
					Cursor: cursor,
				},
			}
			if scheduleStatus != "" {
				opts.Status = scheduleStatus
			}
			resp, err := hubCtx.Client.Schedules(projectID).List(ctx, opts)
			if err != nil {
				return nil, "", 0, err
			}
			if resp.Scope != "" {
				scope = resp.Scope
			}
			if !resp.ServerTime.IsZero() {
				serverTime = resp.ServerTime
			}
			if agentFilter == "" {
				return resp.Schedules, resp.NextCursor, resp.TotalCount, nil
			}
			filtered := make([]hubclient.Schedule, 0, len(resp.Schedules))
			for _, sched := range resp.Schedules {
				if schedulePayloadMatchesAgent(sched.Payload, agentFilter) {
					filtered = append(filtered, sched)
				}
			}
			return filtered, resp.NextCursor, 0, nil
		})
		if err != nil {
			return wrapHubError(fmt.Errorf("failed to list recurring schedules: %w", err))
		}
		if agentFilter != "" {
			totalMatched := len(schedulesRes.Items)
			if !scheduleListAll && totalMatched > limit {
				schedulesRes.Items = schedulesRes.Items[:limit]
				schedulesRes.Truncated = true
				schedulesRes.TotalCount = totalMatched
				schedulesRes.NextCursor = ""
			} else {
				schedulesRes.Truncated = false
				schedulesRes.TotalCount = totalMatched
			}
		}
		schedulesResp = &hubclient.ListSchedulesResponse{
			Scope:      scope,
			Schedules:  schedulesRes.Items,
			NextCursor: schedulesRes.NextCursor,
			TotalCount: schedulesRes.TotalCount,
			ServerTime: serverTime,
		}
		output.Schedules = &schedulesListJSON{
			ListSchedulesResponse: schedulesResp,
			Truncated:             schedulesRes.Truncated,
		}
	}

	callerScoped := isCallerScopedScheduleView(hubCtx, eventsResp, schedulesResp)
	if callerScoped {
		output.Scope = hubclient.ScheduleListScopeCaller
	}

	emitNotices := func() {
		printListTruncationNotice(os.Stderr, len(eventsRes.Items), eventsRes.TotalCount, eventsRes.Truncated, "scheduled events", "limit", "all")
		printListTruncationNotice(os.Stderr, len(schedulesRes.Items), schedulesRes.TotalCount, schedulesRes.Truncated, "recurring schedules", "limit", "all")
	}

	if isJSONOutput() {
		if err := outputJSON(output); err != nil {
			return err
		}
		emitNotices()
		return nil
	}

	hasEvents := showEvents && eventsResp != nil && len(eventsResp.Events) > 0
	hasSchedules := showRecurring && schedulesResp != nil && len(schedulesResp.Schedules) > 0
	if !hasEvents && !hasSchedules {
		if callerScoped {
			fmt.Println("No scheduled events or recurring schedules held by this agent (other project schedules are hidden).")
		} else {
			fmt.Println("No scheduled events or recurring schedules found.")
		}
		emitNotices()
		return nil
	}

	if callerScoped {
		fmt.Println("Note: showing only schedules and events held by this agent (other project schedules are hidden).")
		fmt.Println()
	}

	printed := false

	// Print one-shot events
	if hasEvents {
		events := eventsResp.Events
		fmt.Printf("SCHEDULED EVENTS (one-shot)\n")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tNAME\tTYPE\tTARGET\tSTATUS\tFIRE AT\tCREATED\tMESSAGE")
		for _, evt := range events {
			id := evt.ID
			if len(id) > 8 {
				id = id[:8]
			}
			name := scheduleEventNameCell(evt.Name)
			target := schedulePayloadTarget(evt.Payload)
			fireAt := scheduleWhen(evt.FireAt, evt.Status)
			created := clitime.Ago(evt.CreatedAt)
			excerpt := schedulePayloadExcerpt(evt.EventType, evt.Payload)
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, name, evt.EventType, target, evt.Status, fireAt, created, excerpt)
		}
		_ = w.Flush()
		printed = true
	}

	// Print recurring schedules
	if hasSchedules {
		schedules := schedulesResp.Schedules
		if printed {
			fmt.Println()
		}
		fmt.Printf("RECURRING SCHEDULES\n")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tNAME\tCRON\tNEXT RUN\tLAST RUN\tERRORS\tSTATUS")
		for _, sched := range schedules {
			id := sched.ID
			if len(id) > 8 {
				id = id[:8]
			}
			nextRun := "-"
			if sched.NextRunAt != nil {
				nextRun = scheduleWhen(*sched.NextRunAt, sched.Status)
			}
			lastRun := scheduleLastRunLabel(sched.LastRunAt, sched.LastRunStatus)
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", id, sched.Name, scheduleCronLabel(sched.CronExpr, sched.TimeZone), nextRun, lastRun, sched.ErrorCount, scheduleStatusLabel(sched.Status, sched.StatusReason))
		}
		_ = w.Flush()
	}

	emitNotices()
	return nil
}

func runScheduleGet(cmd *cobra.Command, args []string) error {
	resourceID := args[0]

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleGetViaHub(ctx, hubCtx, projectID, resourceID)
}

func scheduleGetViaHub(ctx context.Context, hubCtx *HubContext, projectID, resourceID string) error {

	// Resolve potentially truncated ID to full UUID (get handles both types)
	fullID, resourceType, err := resolveScheduleID(ctx, hubCtx, projectID, resourceID, "")
	if err != nil {
		return err
	}

	// If we know the resource type from prefix resolution, try that first
	if resourceType == "event" {
		evt, err := hubCtx.Client.ScheduledEvents(projectID).Get(ctx, fullID)
		if err != nil {
			return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to get scheduled event: %w", err))
		}
		if isJSONOutput() {
			return outputJSON(evt)
		}
		printEventDetail(evt)
		return nil
	}
	if resourceType == "schedule" {
		sched, err := hubCtx.Client.Schedules(projectID).Get(ctx, fullID)
		if err != nil {
			return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to get recurring schedule: %w", err))
		}
		if isJSONOutput() {
			return outputJSON(sched)
		}
		printScheduleDetail(sched, fetchLatestScheduleExecSummary(ctx, hubCtx, projectID, sched))
		return nil
	}

	// Full UUID provided (resourceType is empty) — try as one-shot event first
	evt, evtErr := hubCtx.Client.ScheduledEvents(projectID).Get(ctx, fullID)
	if evtErr == nil {
		if isJSONOutput() {
			return outputJSON(evt)
		}
		printEventDetail(evt)
		return nil
	}

	// Try as recurring schedule
	sched, schedErr := hubCtx.Client.Schedules(projectID).Get(ctx, fullID)
	if schedErr == nil {
		if isJSONOutput() {
			return outputJSON(sched)
		}
		printScheduleDetail(sched, fetchLatestScheduleExecSummary(ctx, hubCtx, projectID, sched))
		return nil
	}

	// If one resource returned a specific error (such as 403 Forbidden on an
	// existing schedule held by another principal) while the other returned
	// 404 Not Found, surface the non-404 error rather than masking it as 404.
	if apiclient.IsNotFoundError(evtErr) && !apiclient.IsNotFoundError(schedErr) {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to get recurring schedule: %w", schedErr))
	}
	return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to get scheduled event or recurring schedule: %w", evtErr))
}

func fetchLatestScheduleExecSummary(ctx context.Context, hubCtx *HubContext, projectID string, sched *hubclient.Schedule) *hubclient.ExecSummary {
	if sched == nil || sched.EventType != "exec" || sched.LastRunAt == nil || hubCtx == nil || hubCtx.Client == nil {
		return nil
	}
	hist, err := hubCtx.Client.Schedules(projectID).History(ctx, sched.ID, &hubclient.ListScheduledEventsOptions{
		Page: apiclient.PageOptions{Limit: 1},
	})
	if err != nil || hist == nil || len(hist.Events) == 0 {
		return nil
	}
	return hist.Events[0].ExecSummary
}

func printEventDetail(evt *hubclient.ScheduledEvent) {
	fmt.Printf("Scheduled Event: %s\n", evt.ID)
	if evt.Name != "" {
		fmt.Printf("  Name:       %s\n", evt.Name)
	}
	fmt.Printf("  Type:       %s\n", evt.EventType)
	fmt.Printf("  Status:     %s\n", evt.Status)
	fmt.Printf("  Fire At:    %s (%s)\n", clitime.Format(evt.FireAt, clitime.Full), scheduleWhen(evt.FireAt, evt.Status))
	fmt.Printf("  Project:      %s\n", evt.ProjectID)
	fmt.Printf("  Created:    %s\n", clitime.Format(evt.CreatedAt, clitime.Full))
	if evt.CreatedBy != "" {
		fmt.Printf("  Created By: %s\n", evt.CreatedBy)
	}
	if evt.FiredAt != nil {
		fmt.Printf("  Fired At:   %s\n", clitime.Format(*evt.FiredAt, clitime.Full))
	}
	if evt.RetryCount > 0 || evt.NextRetryAt != nil || evt.RetryDeadlineAt != nil || evt.FailureReason != "" {
		fmt.Printf("  Retries:     %d\n", evt.RetryCount)
		if evt.Status == "waiting" && evt.NextRetryAt != nil {
			fmt.Printf("  Next Retry:  %s (%s)\n", clitime.Format(*evt.NextRetryAt, clitime.Full), scheduleWhen(*evt.NextRetryAt, "pending"))
		}
		if evt.RetryDeadlineAt != nil {
			fmt.Printf("  Retry Until: %s (%s)\n", clitime.Format(*evt.RetryDeadlineAt, clitime.Full), clitime.Relative(*evt.RetryDeadlineAt))
		}
		if evt.FailureReason != "" {
			fmt.Printf("  Reason:      %s\n", evt.FailureReason)
		}
	}
	if evt.Error != "" {
		fmt.Printf("  Error:      %s\n", evt.Error)
	}
	if evt.ScheduleID != "" {
		fmt.Printf("  Schedule:   %s\n", evt.ScheduleID)
	}

	printSchedulePayloadDetail(evt.EventType, evt.Payload)
	if evt.ExecSummary != nil {
		printEventExecSummary(evt.ExecSummary)
	}
}

func printEventExecSummary(s *hubclient.ExecSummary) {
	fmt.Printf("  Outcome:    %s\n", s.Outcome)
	if s.ExitCode != nil {
		fmt.Printf("  Exit Code:  %d\n", *s.ExitCode)
	}
	if s.DurationMS != nil {
		fmt.Printf("  Duration:   %s\n", formatExecDurationMS(*s.DurationMS))
	}
	if s.OutputBytes != nil {
		fmt.Printf("  Output:     %d B\n", *s.OutputBytes)
	}
	if s.CaptureMode != "" {
		fmt.Printf("  Capture:    %s\n", s.CaptureMode)
	}
	if s.OutputStatus != "" {
		fmt.Printf("  Out Status: %s\n", s.OutputStatus)
	}
}

func printScheduleDetail(sched *hubclient.Schedule, lastExec *hubclient.ExecSummary) {
	fmt.Printf("Recurring Schedule: %s\n", sched.ID)
	fmt.Printf("  Name:       %s\n", sched.Name)
	fmt.Printf("  Status:     %s\n", sched.Status)
	if sched.StatusReason != "" {
		fmt.Printf("  Reason:     %s\n", sched.StatusReason)
	}
	fmt.Printf("  Cron:       %s\n", sched.CronExpr)
	fmt.Printf("  Zone:       %s\n", scheduleZoneLabel(sched.TimeZone))
	if sched.NextRunAt != nil {
		fmt.Printf("  Next Run:   %s (%s)\n", clitime.Format(*sched.NextRunAt, clitime.Full), scheduleWhen(*sched.NextRunAt, sched.Status))
	}
	if sched.LastRunAt != nil {
		lastRunInfo := clitime.Format(*sched.LastRunAt, clitime.Full)
		if sched.LastRunStatus != "" {
			lastRunInfo += " (" + sched.LastRunStatus + ")"
		}
		fmt.Printf("  Last Run:   %s\n", lastRunInfo)
	}
	fmt.Printf("  Event Type: %s\n", sched.EventType)
	fmt.Printf("  Project:      %s\n", sched.ProjectID)
	fmt.Printf("  Created:    %s\n", clitime.Format(sched.CreatedAt, clitime.Full))
	if sched.CreatedBy != "" {
		fmt.Printf("  Created By: %s\n", sched.CreatedBy)
	}
	fmt.Printf("  Run Count:  %d total", sched.RunCount)
	if sched.ErrorCount > 0 {
		fmt.Printf(", %d errors", sched.ErrorCount)
	}
	fmt.Println()
	if sched.LastRunError != "" {
		fmt.Printf("  Last Error: %s\n", sched.LastRunError)
	}
	if lastExec != nil {
		fmt.Printf("  Last Outcome: %s\n", lastExec.Outcome)
		if lastExec.ExitCode != nil {
			fmt.Printf("  Last Exit Code: %d\n", *lastExec.ExitCode)
		}
	}

	printSchedulePayloadDetail(sched.EventType, sched.Payload)
}

type execPayloadView struct {
	AgentID         string   `json:"agentId"`
	AgentName       string   `json:"agentName"`
	Command         []string `json:"command"`
	TimeoutSeconds  int      `json:"timeoutSeconds"`
	CaptureOutput   string   `json:"captureOutput"`
	Wake            bool     `json:"wake"`
	CommandRedacted bool     `json:"commandRedacted"`
	Argc            int      `json:"argc"`
	CommandSHA256   string   `json:"commandSha256"`
}

func formatExecArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = strconv.Quote(a)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func formatExecDurationMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return (time.Duration(ms) * time.Millisecond).String()
}

func printSchedulePayloadDetail(eventType, rawPayload string) {
	if eventType == "exec" {
		var p execPayloadView
		if rawPayload != "" {
			_ = json.Unmarshal([]byte(rawPayload), &p)
		}
		if p.AgentName != "" {
			fmt.Printf("  Agent:      %s\n", p.AgentName)
		} else if p.AgentID != "" {
			fmt.Printf("  Agent:      %s\n", p.AgentID)
		}
		if p.CommandRedacted {
			if p.CommandSHA256 != "" {
				fmt.Printf("  Command:    <redacted, %d args, sha256:%s>\n", p.Argc, p.CommandSHA256)
			} else {
				fmt.Printf("  Command:    <redacted>\n")
			}
		} else if len(p.Command) > 0 {
			fmt.Printf("  Command:    %s\n", formatExecArgv(p.Command))
		}
		isCorruptRedacted := p.CommandRedacted && p.CommandSHA256 == "" && p.AgentID == "" && p.AgentName == "" && p.TimeoutSeconds == 0 && !p.Wake
		if !isCorruptRedacted && rawPayload != "" {
			timeoutSec := p.TimeoutSeconds
			if timeoutSec <= 0 {
				timeoutSec = defaultExecTimeoutSeconds
			}
			fmt.Printf("  Timeout:    %ds\n", timeoutSec)
			if p.CaptureOutput != "" {
				fmt.Printf("  Capture:    %s\n", p.CaptureOutput)
			}
			fmt.Printf("  Wake:       %t\n", p.Wake)
		}
		return
	}

	var payload map[string]interface{}
	if rawPayload != "" {
		_ = json.Unmarshal([]byte(rawPayload), &payload)
	}
	if agentName, ok := payload["agentName"].(string); ok && agentName != "" {
		fmt.Printf("  Agent:      %s\n", agentName)
	}
	if message, ok := payload["message"].(string); ok && message != "" {
		fmt.Printf("  Message:    %q\n", message)
	}
	if eventType == "message" {
		wake, _ := payload["wake"].(bool)
		interrupt, _ := payload["interrupt"].(bool)
		fmt.Printf("  Wake:       %t\n", wake)
		fmt.Printf("  Interrupt:  %t\n", interrupt)
	}
	if template, ok := payload["template"].(string); ok && template != "" {
		fmt.Printf("  Template:   %s\n", template)
	}
	if task, ok := payload["task"].(string); ok && task != "" {
		fmt.Printf("  Task:       %q\n", task)
	}
	if branch, ok := payload["branch"].(string); ok && branch != "" {
		fmt.Printf("  Branch:     %s\n", branch)
	}
}

func runScheduleEventsOutput(cmd *cobra.Command, args []string) error {
	eventID := args[0]

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, _, err := resolveScheduleID(ctx, hubCtx, projectID, eventID, "event")
	if err != nil {
		return err
	}

	out, err := hubCtx.Client.ScheduledEvents(projectID).GetOutput(ctx, fullID)
	if err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to get scheduled event output: %w", err))
	}
	return writeExecOutput(out)
}

func writeExecOutput(out *hubclient.ExecOutput) error {
	if isJSONOutput() {
		return outputJSON(out)
	}
	return writeExecOutputText(out)
}

func writeExecOutputText(out *hubclient.ExecOutput) error {
	if len(out.Output) == 0 {
		if out.OutputStatus != "" {
			fmt.Printf("No captured output (status: %s).\n", out.OutputStatus)
		} else {
			fmt.Println("No captured output.")
		}
		return nil
	}
	switch out.CaptureMode {
	case agentcontrol.ExecCaptureJSON:
		var buf bytes.Buffer
		if err := json.Indent(&buf, out.Output, "", "  "); err != nil {
			fmt.Println(string(out.Output))
			return nil
		}
		fmt.Println(buf.String())
	case agentcontrol.ExecCaptureTail:
		var s string
		if err := json.Unmarshal(out.Output, &s); err != nil {
			fmt.Println(string(out.Output))
			return nil
		}
		if strings.HasSuffix(s, "\n") {
			fmt.Print(s)
		} else {
			fmt.Println(s)
		}
	default:
		fmt.Println(string(out.Output))
	}
	return nil
}

func parseExecCaptureOutput(raw string) (string, error) {
	switch raw {
	case "", "none":
		return "", nil
	case agentcontrol.ExecCaptureJSON, agentcontrol.ExecCaptureTail:
		return raw, nil
	default:
		return "", fmt.Errorf("invalid --capture-output %q: must be none, json, or tail", raw)
	}
}

func runScheduleCancel(cmd *cobra.Command, args []string) error {
	eventRef := args[0]

	hubCtx, projectID, ctx, cancel, err := scheduleHubContextWithTimeout(allPagesTimeout)
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleCancelViaHub(ctx, hubCtx, projectID, eventRef)
}

func scheduleCancelViaHub(ctx context.Context, hubCtx *HubContext, projectID, eventRef string) error {
	// Resolve full UUID, unique ID prefix, or unique event name among caller's visible events.
	fullID, err := resolveScheduledEventForCancel(ctx, hubCtx, projectID, eventRef)
	if err != nil {
		return err
	}

	if err := hubCtx.Client.ScheduledEvents(projectID).Cancel(ctx, fullID); err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to cancel scheduled event: %w", err))
	}

	return outputActionResult(ActionResult{
		Status:  "ok",
		Command: "schedule cancel",
		Message: fmt.Sprintf("Scheduled event %s cancelled.", fullID),
	})
}

func resolveScheduledEventForCancel(ctx context.Context, hubCtx *HubContext, projectID, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("scheduled event ID or name is required")
	}
	if uuid.Validate(ref) == nil {
		return ref, nil
	}

	var scope string
	eventsRes, err := fetchListPages(ctx, 0, true, 200, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.ScheduledEvent, string, int, error) {
		resp, err := hubCtx.Client.ScheduledEvents(projectID).List(ctx, &hubclient.ListScheduledEventsOptions{
			Page: apiclient.PageOptions{
				Limit:  pageLimit,
				Cursor: cursor,
			},
		})
		if err != nil {
			return nil, "", 0, err
		}
		if resp.Scope != "" {
			scope = resp.Scope
		}
		return resp.Events, resp.NextCursor, resp.TotalCount, nil
	})
	if err != nil {
		return "", fmt.Errorf("failed to list scheduled events for cancel resolution: %w", err)
	}

	var idMatches []hubclient.ScheduledEvent
	var nameMatches []hubclient.ScheduledEvent
	for _, evt := range eventsRes.Items {
		if strings.HasPrefix(evt.ID, ref) {
			idMatches = append(idMatches, evt)
		}
		if evt.Name != "" && evt.Name == ref {
			nameMatches = append(nameMatches, evt)
		}
	}

	if len(idMatches) == 0 && len(nameMatches) == 0 {
		evtResp := &hubclient.ListScheduledEventsResponse{Scope: scope}
		if isCallerScopedScheduleView(hubCtx, evtResp, nil) {
			return "", &schedulePrefixError{
				sentinel: errSchedulePrefixNotFound,
				msg: fmt.Sprintf(
					"no scheduled event held by this agent found matching ID prefix or name %q (agent callers only see events they hold; events held by another principal are not visible)",
					ref),
			}
		}
		return "", &schedulePrefixError{
			sentinel: errSchedulePrefixNotFound,
			msg:      fmt.Sprintf("no scheduled event found matching ID prefix or name %q", ref),
		}
	}

	if len(idMatches) > 0 && len(nameMatches) == 0 {
		if len(idMatches) == 1 {
			return idMatches[0].ID, nil
		}
		return "", &schedulePrefixError{
			sentinel: errSchedulePrefixAmbiguous,
			msg: fmt.Sprintf("ambiguous ID prefix %q matches %d scheduled events:\n%s\nCancel by full or longer ID prefix instead.",
				ref, len(idMatches), formatCancelEventCandidates(idMatches)),
		}
	}

	if len(nameMatches) > 0 && len(idMatches) == 0 {
		pending := filterPendingScheduledEvents(nameMatches)
		switch len(pending) {
		case 1:
			return pending[0].ID, nil
		case 0:
			if len(nameMatches) == 1 {
				return "", fmt.Errorf("scheduled event %q (%s) has status %q and cannot be cancelled", ref, nameMatches[0].ID, nameMatches[0].Status)
			}
			return "", fmt.Errorf("no pending scheduled event named %q (matched %d non-pending events):\n%s",
				ref, len(nameMatches), formatCancelEventCandidates(nameMatches))
		default:
			return "", &schedulePrefixError{
				sentinel: errSchedulePrefixAmbiguous,
				msg: fmt.Sprintf("ambiguous event name %q matches %d pending scheduled events:\n%s\nCancel by ID or unique ID prefix instead.",
					ref, len(pending), formatCancelEventCandidates(pending)),
			}
		}
	}

	// Both ID prefix and name matched: deduplicate by ID.
	seen := make(map[string]struct{}, len(idMatches)+len(nameMatches))
	combined := make([]hubclient.ScheduledEvent, 0, len(idMatches)+len(nameMatches))
	for _, evt := range append(idMatches, nameMatches...) {
		if _, ok := seen[evt.ID]; ok {
			continue
		}
		seen[evt.ID] = struct{}{}
		combined = append(combined, evt)
	}
	if len(combined) == 1 {
		return combined[0].ID, nil
	}
	pending := filterPendingScheduledEvents(combined)
	switch len(pending) {
	case 1:
		return pending[0].ID, nil
	case 0:
		return "", fmt.Errorf("no pending scheduled event matching %q (matched %d non-pending events):\n%s",
			ref, len(combined), formatCancelEventCandidates(combined))
	default:
		return "", &schedulePrefixError{
			sentinel: errSchedulePrefixAmbiguous,
			msg: fmt.Sprintf("ambiguous event reference %q matches %d pending scheduled events:\n%s\nCancel by full or unique ID prefix instead.",
				ref, len(pending), formatCancelEventCandidates(pending)),
		}
	}
}

func filterPendingScheduledEvents(events []hubclient.ScheduledEvent) []hubclient.ScheduledEvent {
	var pending []hubclient.ScheduledEvent
	for _, evt := range events {
		if evt.Status == "pending" || evt.Status == "waiting" {
			pending = append(pending, evt)
		}
	}
	return pending
}

func formatCancelEventCandidates(events []hubclient.ScheduledEvent) string {
	var b strings.Builder
	for i, evt := range events {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "  %s  name=%s  type=%s  status=%s  fire_at=%s",
			evt.ID, scheduleEventNameCell(evt.Name), evt.EventType, evt.Status, scheduleWhen(evt.FireAt, evt.Status))
	}
	return b.String()
}

func parseExecTimeoutSeconds(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid --timeout %q: must be a duration such as 60s or 5m", raw)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--timeout must be positive (between 1s and %ds)", agentcontrol.MaxExecTimeoutSec)
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("--timeout must be whole seconds (got %s)", raw)
	}
	secs := int(d / time.Second)
	if secs < 1 || secs > agentcontrol.MaxExecTimeoutSec {
		return 0, fmt.Errorf("--timeout must be between 1s and %ds (60m)", agentcontrol.MaxExecTimeoutSec)
	}
	return secs, nil
}

func extractExecCommandArgs(cmd *cobra.Command, args []string) ([]string, error) {
	if cmd != nil {
		dash := cmd.ArgsLenAtDash()
		if dash < 0 {
			if len(args) > 0 {
				return nil, fmt.Errorf("exec command must follow '--' (e.g. -- %s)", args[0])
			}
			return nil, fmt.Errorf("command is required after '--' for exec")
		}
		if dash > 0 {
			return nil, fmt.Errorf("unexpected arguments before '--': %v", args[:dash])
		}
		args = args[dash:]
	}
	if err := agentcontrol.ValidateExecArgv(args); err != nil {
		return nil, describeExecArgvError(args, err)
	}
	return args, nil
}

func describeExecArgvError(args []string, fallback error) error {
	if len(args) == 0 {
		return fmt.Errorf("command is required after '--' for exec")
	}
	if len(args) > agentcontrol.MaxExecArgc {
		return fmt.Errorf("exec command exceeds maximum of %d arguments", agentcontrol.MaxExecArgc)
	}
	if args[0] == "" {
		return fmt.Errorf("exec command argv[0] must not be empty")
	}
	total := 0
	for i, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return fmt.Errorf("exec command argument %d contains a NUL byte", i)
		}
		if len(arg) > agentcontrol.MaxExecArgBytes {
			return fmt.Errorf("exec command argument %d exceeds %d bytes", i, agentcontrol.MaxExecArgBytes)
		}
		total += len(arg)
	}
	if total > agentcontrol.MaxExecArgvBytes {
		return fmt.Errorf("exec command exceeds total limit of %d bytes", agentcontrol.MaxExecArgvBytes)
	}
	return fmt.Errorf("invalid exec command: %w", fallback)
}

// resolveScheduleCreateAgent returns the target agent for one-shot schedule
// creation: an explicit --agent value wins; otherwise, when running inside an
// agent (SCION_AGENT_NAME set), it defaults to the calling agent.
func resolveScheduleCreateAgent(explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if name := strings.TrimSpace(os.Getenv("SCION_AGENT_NAME")); name != "" {
		return name
	}
	return ""
}

func validateScheduleTypeFlags(cmd *cobra.Command, args []string, resourcePlural, targetAgent string) error {
	switch scheduleType {
	case "message":
		if targetAgent == "" {
			return fmt.Errorf("--agent is required for message %s", resourcePlural)
		}
		if scheduleMessage == "" {
			return fmt.Errorf("--message is required for message %s", resourcePlural)
		}
		if scheduleTimeout != "" {
			return fmt.Errorf("--timeout is only valid with --type exec")
		}
		if scheduleCaptureOutput != "" {
			return fmt.Errorf("--capture-output is only valid with --type exec")
		}
		if cmd != nil && cmd.ArgsLenAtDash() >= 0 {
			return fmt.Errorf("command arguments after '--' are only valid with --type exec")
		}
	case "exec":
		if targetAgent == "" {
			return fmt.Errorf("--agent is required for exec %s", resourcePlural)
		}
		if scheduleMessage != "" {
			return fmt.Errorf("--message cannot be used with --type exec (pass command after '--')")
		}
		if scheduleInterrupt {
			return fmt.Errorf("--interrupt cannot be used with --type exec")
		}
		if _, err := parseExecTimeoutSeconds(scheduleTimeout); err != nil {
			return err
		}
		if _, err := parseExecCaptureOutput(scheduleCaptureOutput); err != nil {
			return err
		}
		if _, err := extractExecCommandArgs(cmd, args); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported event type: %q (supported: message, exec)", scheduleType)
	}
	return nil
}

// scheduleCreateArgs validates schedule create's flags (timing and the
// type-specific flags). It is the command's Args validator, so it runs
// before root's PersistentPreRunE and its errors keep the usage block
// (ptone/scion#2859).
func scheduleCreateArgs(cmd *cobra.Command, args []string) error {
	if scheduleIn == "" && scheduleAt == "" {
		return fmt.Errorf("either --in or --at is required")
	}
	if scheduleIn != "" && scheduleAt != "" {
		return fmt.Errorf("--in and --at are mutually exclusive")
	}

	return validateScheduleTypeFlags(cmd, args, "events", resolveScheduleCreateAgent(scheduleAgent))
}

func runScheduleCreate(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleCreateViaHub(ctx, hubCtx, projectID, cmd, args)
}

func scheduleCreateViaHub(ctx context.Context, hubCtx *HubContext, projectID string, cmd *cobra.Command, args []string) error {
	req, err := buildCreateEventRequestForCmd(cmd, args)
	if err != nil {
		return err
	}
	evt, err := hubCtx.Client.ScheduledEvents(projectID).Create(ctx, req)
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to create scheduled event: %w", err))
	}

	if isJSONOutput() {
		return outputJSON(evt)
	}

	fmt.Printf("Scheduled event created: %s\n", evt.ID)
	if evt.Name != "" {
		fmt.Printf("  Name:    %s\n", evt.Name)
	}
	fmt.Printf("  Type:    %s\n", evt.EventType)
	fmt.Printf("  Fire At: %s\n", clitime.Format(evt.FireAt, clitime.Full))
	fmt.Printf("cancel with: scion schedule cancel %s\n", evt.ID)

	return nil
}

func validateScheduleCreateRecurring(cmd *cobra.Command, args []string) error {
	if scheduleName == "" {
		return newUsageError("--name is required")
	}
	if scheduleCron == "" {
		return newUsageError("--cron is required")
	}
	if err := validateScheduleTypeFlags(cmd, args, "schedules", scheduleAgent); err != nil {
		return newUsageError("%s", err.Error())
	}
	return nil
}

func runScheduleCreateRecurring(cmd *cobra.Command, args []string) error {
	if err := validateScheduleCreateRecurring(cmd, args); err != nil {
		return err
	}

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleCreateRecurringViaHub(ctx, hubCtx, projectID, cmd, args)
}

func scheduleCreateRecurringViaHub(ctx context.Context, hubCtx *HubContext, projectID string, cmd *cobra.Command, args []string) error {
	req, err := buildCreateRecurringRequestForCmd(cmd, args)
	if err != nil {
		return err
	}
	sched, err := hubCtx.Client.Schedules(projectID).Create(ctx, req)
	if err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to create recurring schedule: %w", err))
	}

	if isJSONOutput() {
		return outputJSON(sched)
	}

	fmt.Printf("Recurring schedule created: %s\n", sched.ID)
	fmt.Printf("  Name:     %s\n", sched.Name)
	fmt.Printf("  Cron:     %s\n", sched.CronExpr)
	fmt.Printf("  Zone:     %s\n", scheduleZoneLabel(sched.TimeZone))
	fmt.Printf("  Status:   %s\n", sched.Status)
	if sched.NextRunAt != nil {
		fmt.Printf("  Next Run: %s\n", clitime.Format(*sched.NextRunAt, clitime.Full))
	}

	return nil
}

// buildCreateEventRequest builds the create request from the create flags.
func buildCreateEventRequest() *hubclient.CreateScheduledEventRequest {
	req := &hubclient.CreateScheduledEventRequest{
		Name:      strings.TrimSpace(scheduleName),
		EventType: scheduleType,
		AgentName: resolveScheduleCreateAgent(scheduleAgent),
		Message:   scheduleMessage,
		Interrupt: scheduleInterrupt,
		Wake:      scheduleWake,
	}
	if scheduleIn != "" {
		req.FireIn = scheduleIn
	} else {
		req.FireAt = scheduleAt
	}
	return req
}

func buildCreateEventRequestForCmd(cmd *cobra.Command, args []string) (*hubclient.CreateScheduledEventRequest, error) {
	if scheduleType != "exec" {
		return buildCreateEventRequest(), nil
	}
	argv, err := extractExecCommandArgs(cmd, args)
	if err != nil {
		return nil, err
	}
	timeoutSecs, err := parseExecTimeoutSeconds(scheduleTimeout)
	if err != nil {
		return nil, err
	}
	captureOutput, err := parseExecCaptureOutput(scheduleCaptureOutput)
	if err != nil {
		return nil, err
	}
	req := &hubclient.CreateScheduledEventRequest{
		Name:           strings.TrimSpace(scheduleName),
		EventType:      scheduleType,
		AgentName:      resolveScheduleCreateAgent(scheduleAgent),
		Wake:           scheduleWake,
		Command:        argv,
		TimeoutSeconds: timeoutSecs,
		CaptureOutput:  captureOutput,
	}
	if scheduleIn != "" {
		req.FireIn = scheduleIn
	} else {
		req.FireAt = scheduleAt
	}
	return req, nil
}

// buildCreateRecurringRequest builds the create request from the
// create-recurring flags.
func buildCreateRecurringRequest() *hubclient.CreateScheduleRequest {
	return &hubclient.CreateScheduleRequest{
		Name:      scheduleName,
		CronExpr:  scheduleCron,
		TimeZone:  scheduleTimeZone,
		EventType: scheduleType,
		AgentName: scheduleAgent,
		Message:   scheduleMessage,
		Interrupt: scheduleInterrupt,
		Wake:      scheduleWake,
	}
}

func buildCreateRecurringRequestForCmd(cmd *cobra.Command, args []string) (*hubclient.CreateScheduleRequest, error) {
	if scheduleType != "exec" {
		return buildCreateRecurringRequest(), nil
	}
	argv, err := extractExecCommandArgs(cmd, args)
	if err != nil {
		return nil, err
	}
	timeoutSecs, err := parseExecTimeoutSeconds(scheduleTimeout)
	if err != nil {
		return nil, err
	}
	captureOutput, err := parseExecCaptureOutput(scheduleCaptureOutput)
	if err != nil {
		return nil, err
	}
	return &hubclient.CreateScheduleRequest{
		Name:           scheduleName,
		CronExpr:       scheduleCron,
		TimeZone:       scheduleTimeZone,
		EventType:      scheduleType,
		AgentName:      scheduleAgent,
		Wake:           scheduleWake,
		Command:        argv,
		TimeoutSeconds: timeoutSecs,
		CaptureOutput:  captureOutput,
	}, nil
}

// scheduleZoneLabel returns the zone a schedule's cron expression is
// evaluated in, for display: the stored IANA name, or UTC when empty.
func scheduleZoneLabel(zone string) string {
	if zone == "" {
		return "UTC"
	}
	return zone
}

// scheduleCronLabel returns the cron column of the schedule list: the
// expression, followed by its zone in parentheses when it is not UTC.
func scheduleCronLabel(expr, zone string) string {
	if zone == "" {
		return expr
	}
	return expr + " (" + zone + ")"
}

func runSchedulePause(cmd *cobra.Command, args []string) error {
	scheduleID := args[0]

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	// Resolve potentially truncated ID to full UUID (pause only targets schedules)
	fullID, _, err := resolveScheduleID(ctx, hubCtx, projectID, scheduleID, "schedule")
	if err != nil {
		return err
	}

	if _, err := hubCtx.Client.Schedules(projectID).Pause(ctx, fullID); err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to pause schedule: %w", err))
	}

	return outputActionResult(ActionResult{
		Status:  "ok",
		Command: "schedule pause",
		Message: fmt.Sprintf("Schedule %s paused.", fullID),
	})
}

func runScheduleResume(cmd *cobra.Command, args []string) error {
	scheduleID := args[0]

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	// Resolve potentially truncated ID to full UUID (resume only targets schedules)
	fullID, _, err := resolveScheduleID(ctx, hubCtx, projectID, scheduleID, "schedule")
	if err != nil {
		return err
	}

	sched, err := hubCtx.Client.Schedules(projectID).Resume(ctx, fullID)
	if err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to resume schedule: %w", err))
	}

	msg := fmt.Sprintf("Schedule %s resumed.", fullID)
	if sched.NextRunAt != nil {
		msg += fmt.Sprintf(" Next run: %s", clitime.Format(*sched.NextRunAt, clitime.Full))
	}

	return outputActionResult(ActionResult{
		Status:  "ok",
		Command: "schedule resume",
		Message: msg,
	})
}

func runScheduleRun(cmd *cobra.Command, args []string) error {
	scheduleID := args[0]

	hubCtx, err := requireHub(projectPath)
	if err != nil {
		return err
	}
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	return scheduleRunViaHub(context.Background(), hubCtx, projectID, scheduleID)
}

func isExecRunTerminal(evt *hubclient.ScheduledEvent) bool {
	if evt == nil {
		return true
	}
	if evt.ExecSummary != nil {
		switch evt.ExecSummary.Outcome {
		case "ok", "nonzero", "timeout", "skipped", "error", "abandoned":
			return true
		}
	}
	switch evt.Status {
	case "failed", "skipped", "cancelled", "expired":
		return true
	}
	return false
}

func scheduleRunWaitTimeout(evt *hubclient.ScheduledEvent) time.Duration {
	timeout := defaultScheduleRunWaitTimeout
	if evt == nil || evt.EventType != "exec" || evt.Payload == "" {
		return timeout
	}
	var p execPayloadView
	if err := json.Unmarshal([]byte(evt.Payload), &p); err == nil && p.TimeoutSeconds > 0 {
		candidate := time.Duration(p.TimeoutSeconds)*time.Second + 30*time.Second
		if candidate > timeout {
			timeout = candidate
		}
	}
	return timeout
}

func pollExecScheduledEvent(ctx context.Context, hubCtx *HubContext, projectID string, initial *hubclient.ScheduledEvent) (*hubclient.ScheduledEvent, bool, error) {
	latest := initial
	delay := scheduleRunInitialPollDelay
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return latest, true, nil
			}
			return latest, false, ctx.Err()
		case <-timer.C:
		}
		delay = scheduleRunPollInterval

		refreshed, err := hubCtx.Client.ScheduledEvents(projectID).Get(ctx, latest.ID)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return latest, true, nil
			}
			return latest, false, err
		}
		latest = refreshed
		if isExecRunTerminal(latest) {
			return latest, false, nil
		}
	}
}

type scheduleRunJSON struct {
	*hubclient.ScheduledEvent
	ExecOutput      *hubclient.ExecOutput `json:"execOutput,omitempty"`
	ExecOutputError string                `json:"execOutputError,omitempty"`
	TimedOut        bool                  `json:"timedOut,omitempty"`
}

func scheduleRunViaHub(ctx context.Context, hubCtx *HubContext, projectID, scheduleID string) error {
	reqCtx, cancelReq := context.WithTimeout(ctx, defaultListTimeout)
	defer cancelReq()

	fullID, _, err := resolveScheduleID(reqCtx, hubCtx, projectID, scheduleID, "schedule")
	if err != nil {
		return err
	}

	evt, err := hubCtx.Client.Schedules(projectID).Run(reqCtx, fullID)
	if err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to run schedule: %w", err))
	}

	timedOut := false
	if evt.EventType == "exec" && !isExecRunTerminal(evt) {
		pollCtx, cancelPoll := context.WithTimeout(ctx, scheduleRunWaitTimeout(evt))
		defer cancelPoll()

		var pollErr error
		evt, timedOut, pollErr = pollExecScheduledEvent(pollCtx, hubCtx, projectID, evt)
		if pollErr != nil {
			return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to check exec schedule run status: %w", pollErr))
		}
	}

	var (
		execOut       *hubclient.ExecOutput
		execOutErrMsg string
	)
	if evt.EventType == "exec" && isExecRunTerminal(evt) &&
		evt.ExecSummary != nil && evt.ExecSummary.CaptureMode != "" && evt.ExecSummary.CaptureMode != "none" {
		outCtx, cancelOut := context.WithTimeout(ctx, defaultListTimeout)
		defer cancelOut()

		out, outErr := hubCtx.Client.ScheduledEvents(projectID).GetOutput(outCtx, evt.ID)
		if outErr != nil {
			if apiclient.IsForbiddenError(outErr) {
				execOutErrMsg = "unavailable (requires attach permission on the target agent)"
			} else {
				execOutErrMsg = outErr.Error()
			}
		} else {
			execOut = out
		}
	}

	if isJSONOutput() {
		return outputJSON(scheduleRunJSON{
			ScheduledEvent:  evt,
			ExecOutput:      execOut,
			ExecOutputError: execOutErrMsg,
			TimedOut:        timedOut,
		})
	}

	fmt.Printf("Schedule %s run triggered.\n", fullID)
	fmt.Printf("  Event ID:   %s\n", evt.ID)
	fmt.Printf("  Type:       %s\n", evt.EventType)
	fmt.Printf("  Status:     %s\n", evt.Status)
	if evt.FiredAt != nil {
		fmt.Printf("  Fired At:   %s\n", clitime.Format(*evt.FiredAt, clitime.Full))
	}
	if evt.RetryCount > 0 || evt.NextRetryAt != nil || evt.RetryDeadlineAt != nil || evt.FailureReason != "" {
		fmt.Printf("  Retries:     %d\n", evt.RetryCount)
		if evt.Status == "waiting" && evt.NextRetryAt != nil {
			fmt.Printf("  Next Retry:  %s (%s)\n", clitime.Format(*evt.NextRetryAt, clitime.Full), scheduleWhen(*evt.NextRetryAt, "pending"))
		}
		if evt.RetryDeadlineAt != nil {
			fmt.Printf("  Retry Until: %s (%s)\n", clitime.Format(*evt.RetryDeadlineAt, clitime.Full), clitime.Relative(*evt.RetryDeadlineAt))
		}
		if evt.FailureReason != "" {
			fmt.Printf("  Reason:      %s\n", evt.FailureReason)
		}
	}
	if evt.Error != "" {
		fmt.Printf("  Error:      %s\n", evt.Error)
	}
	if evt.ExecSummary != nil {
		printEventExecSummary(evt.ExecSummary)
	}
	if timedOut {
		fmt.Printf("  Note:       timed out waiting for exec run to complete; inspect with 'scion schedule get %s'\n", evt.ID)
	}
	if execOutErrMsg != "" {
		fmt.Printf("  Captured:   %s\n", execOutErrMsg)
	} else if execOut != nil {
		if len(execOut.Output) == 0 {
			if execOut.OutputStatus != "" {
				fmt.Printf("No captured output (status: %s).\n", execOut.OutputStatus)
			} else {
				fmt.Println("No captured output.")
			}
		} else {
			fmt.Println("\nCaptured Output:")
			if err := writeExecOutputText(execOut); err != nil {
				return err
			}
		}
	}

	return nil
}

func runScheduleDelete(cmd *cobra.Command, args []string) error {
	scheduleID := args[0]

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleDeleteViaHub(ctx, hubCtx, projectID, scheduleID)
}

func oneShotDeleteHintError(id string) error {
	return fmt.Errorf("%s is a one-shot scheduled event, not a recurring schedule; use 'scion schedule cancel %s' to cancel it", id, id)
}

func scheduleDeleteViaHub(ctx context.Context, hubCtx *HubContext, projectID, scheduleID string) error {
	// Resolve potentially truncated ID to full UUID (delete only targets schedules)
	fullID, _, err := resolveScheduleID(ctx, hubCtx, projectID, scheduleID, "schedule")
	if err != nil {
		// If prefix resolution found no recurring schedule, check whether the
		// prefix matches a one-shot scheduled event so we can point the caller
		// to 'scion schedule cancel' instead of a misleading schedule-not-found
		// or agent caller-scope error.
		if errors.Is(err, errSchedulePrefixNotFound) {
			if evtID, _, evtErr := resolveScheduleID(ctx, hubCtx, projectID, scheduleID, "event"); evtErr == nil {
				return oneShotDeleteHintError(evtID)
			} else if errors.Is(evtErr, errSchedulePrefixAmbiguous) {
				return fmt.Errorf("%w (one-shot scheduled events cannot be deleted; use 'scion schedule cancel <id>' to cancel them)", evtErr)
			}
		}
		return err
	}

	if err := hubCtx.Client.Schedules(projectID).Delete(ctx, fullID); err != nil {
		if apiclient.IsNotFoundError(err) {
			if _, evtErr := hubCtx.Client.ScheduledEvents(projectID).Get(ctx, fullID); evtErr == nil {
				return oneShotDeleteHintError(fullID)
			} else if apiclient.IsForbiddenError(evtErr) {
				return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to delete schedule: %w", evtErr))
			}
		}
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to delete schedule: %w", err))
	}

	return outputActionResult(ActionResult{
		Status:  "ok",
		Command: "schedule delete",
		Message: fmt.Sprintf("Schedule %s deleted.", fullID),
	})
}

func runScheduleHistory(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		// No schedule ID - list all events (already done via 'schedule list --type events')
		return newUsageError("schedule ID is required for history (usage: scion schedule history <id>)")
	}

	hubCtx, projectID, ctx, cancel, err := scheduleHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	return scheduleHistoryViaHub(ctx, hubCtx, projectID, args[0])
}

func scheduleHistoryViaHub(ctx context.Context, hubCtx *HubContext, projectID, scheduleID string) error {
	// Resolve potentially truncated ID to full UUID (history only targets schedules)
	fullID, _, resolveErr := resolveScheduleID(ctx, hubCtx, projectID, scheduleID, "schedule")
	if resolveErr != nil {
		return resolveErr
	}

	resp, err := hubCtx.Client.Schedules(projectID).History(ctx, fullID, nil)
	if err != nil {
		return wrapScheduleHubError(hubCtx, fmt.Errorf("failed to get schedule history: %w", err))
	}

	if isJSONOutput() {
		return outputJSON(resp)
	}

	printScheduleHistory(resp.Events)
	return nil
}

func printScheduleHistory(events []hubclient.ScheduledEvent) {
	if len(events) == 0 {
		fmt.Println("No execution history found.")
		return
	}

	hasExec := false
	for _, evt := range events {
		if evt.EventType == "exec" || evt.ExecSummary != nil {
			hasExec = true
			break
		}
	}

	fmt.Printf("EXECUTION HISTORY (%d events)\n", len(events))
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if hasExec {
		_, _ = fmt.Fprintln(w, "ID\tSTATUS\tOUTCOME\tEXIT\tDURATION\tOUTPUT\tFIRED AT\tERROR")
	} else {
		_, _ = fmt.Fprintln(w, "ID\tSTATUS\tFIRED AT\tERROR")
	}
	for _, evt := range events {
		id := evt.ID
		if len(id) > 8 {
			id = id[:8]
		}
		firedAt := "-"
		if evt.FiredAt != nil {
			firedAt = clitime.Ago(*evt.FiredAt)
		}
		errStr := "-"
		if evt.Error != "" {
			errStr = evt.Error
			if len(errStr) > 60 {
				errStr = errStr[:60] + "..."
			}
		}
		statusLabel := scheduleHistoryStatusLabel(evt)
		if hasExec {
			outcome, exitStr, durStr, outStr := "-", "-", "-", "-"
			if evt.ExecSummary != nil {
				if evt.ExecSummary.Outcome != "" {
					outcome = evt.ExecSummary.Outcome
				}
				if evt.ExecSummary.ExitCode != nil {
					exitStr = strconv.Itoa(*evt.ExecSummary.ExitCode)
				}
				if evt.ExecSummary.DurationMS != nil {
					durStr = formatExecDurationMS(*evt.ExecSummary.DurationMS)
				}
				if evt.ExecSummary.OutputBytes != nil {
					outStr = fmt.Sprintf("%d B", *evt.ExecSummary.OutputBytes)
				}
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, statusLabel, outcome, exitStr, durStr, outStr, firedAt, errStr)
		} else {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", id, statusLabel, firedAt, errStr)
		}
	}
	_ = w.Flush()
}

func init() {
	rootCmd.AddCommand(scheduleCmd)

	scheduleCmd.AddCommand(scheduleListCmd)
	scheduleCmd.AddCommand(scheduleGetCmd)
	scheduleEventsCmd.AddCommand(scheduleEventsOutputCmd)
	scheduleCmd.AddCommand(scheduleEventsCmd)
	scheduleCmd.AddCommand(scheduleCancelCmd)
	scheduleCmd.AddCommand(scheduleCreateCmd)
	scheduleCmd.AddCommand(scheduleCreateRecurringCmd)
	scheduleCmd.AddCommand(schedulePauseCmd)
	scheduleCmd.AddCommand(scheduleResumeCmd)
	scheduleCmd.AddCommand(scheduleRunCmd)
	scheduleCmd.AddCommand(scheduleDeleteCmd)
	scheduleCmd.AddCommand(scheduleHistoryCmd)

	// List flags
	scheduleListCmd.Flags().StringVar(&scheduleStatus, "status", "", "Filter by status (pending, firing, waiting, fired, skipped, cancelled, expired, failed, active, paused)")
	scheduleListCmd.Flags().StringVar(&scheduleType, "type", "", "Filter by event type (message, dispatch_agent, exec)")
	scheduleListCmd.Flags().StringVar(&scheduleListAgent, "agent", "", "Filter by target agent name or ID")
	scheduleListCmd.Flags().StringVar(&scheduleListType, "show", "", "Filter by resource type: events, recurring, or all (default: all)")
	scheduleListCmd.Flags().IntVar(&scheduleListLimit, "limit", 50, "Maximum number of events and schedules to show per section")
	scheduleListCmd.Flags().BoolVar(&scheduleListAll, "all", false, "Return all events and schedules without a limit")

	// Create one-shot flags
	registerScheduleCreateFlags(scheduleCreateCmd)

	// Create recurring flags
	registerScheduleCreateRecurringFlags(scheduleCreateRecurringCmd)
}

func registerScheduleCreateFlags(c *cobra.Command) {
	c.Flags().StringVar(&scheduleName, "name", "", "Optional name for the scheduled event")
	c.Flags().StringVar(&scheduleType, "type", "message", "Event type (message or exec)")
	c.Flags().StringVar(&scheduleIn, "in", "", "Schedule after a duration (e.g. 30m, 1h)")
	c.Flags().StringVar(&scheduleAt, "at", "", "Schedule at an absolute time (ISO 8601)")
	c.Flags().StringVar(&scheduleAgent, "agent", "", "Target agent name (defaults to the calling agent when run inside an agent)")
	c.Flags().StringVar(&scheduleMessage, "message", "", "Message body (message events)")
	c.Flags().BoolVar(&scheduleInterrupt, "interrupt", false, "Message events only: interrupt the agent")
	c.Flags().BoolVar(&scheduleWake, "wake", false, "Resume the target agent if it is suspended when the event fires (message and exec; requires permission to start it)")
	c.Flags().StringVar(&scheduleTimeout, "timeout", "", "Exec events only: command timeout as a whole-second duration from 1s to 60m (default 60s)")
	c.Flags().StringVar(&scheduleCaptureOutput, "capture-output", "", "Exec events only: opt-in output capture mode (none, json, or tail; default none)")
}

func registerScheduleCreateRecurringFlags(c *cobra.Command) {
	c.Flags().StringVar(&scheduleName, "name", "", "Schedule name (required)")
	c.Flags().StringVar(&scheduleCron, "cron", "", "Cron expression, evaluated in --time-zone (required, 5-field: minute hour day month weekday)")
	c.Flags().StringVar(&scheduleTimeZone, "time-zone", "", "IANA time zone the cron expression is evaluated in, e.g. America/Los_Angeles (default UTC)")
	c.Flags().StringVar(&scheduleType, "type", "message", "Event type (message or exec)")
	c.Flags().StringVar(&scheduleAgent, "agent", "", "Target agent name")
	c.Flags().StringVar(&scheduleMessage, "message", "", "Message body (message schedules)")
	c.Flags().BoolVar(&scheduleInterrupt, "interrupt", false, "Message schedules only: interrupt the agent")
	c.Flags().BoolVar(&scheduleWake, "wake", false, "Resume the target agent if it is suspended when the schedule fires (message and exec; requires permission to start it)")
	c.Flags().StringVar(&scheduleTimeout, "timeout", "", "Exec schedules only: command timeout as a whole-second duration from 1s to 60m (default 60s)")
	c.Flags().StringVar(&scheduleCaptureOutput, "capture-output", "", "Exec schedules only: opt-in output capture mode (none, json, or tail; default none)")
}

// scheduleWhen renders a scheduled time relative to now. A pending time that
// is already due reads "now", as in the web scheduler views, rather than
// "Xm ago"; every other time uses clitime.Relative.
func scheduleWhen(t time.Time, status string) string {
	if status == "pending" && !t.IsZero() && !t.After(clitime.Now()) {
		return "now"
	}
	return clitime.Relative(t)
}

// scheduleStatusLabel renders a recurring schedule's status for the list
// table, with the system reason it was paused, if any, in parentheses (for
// example "paused (creator_deleted)").
func scheduleStatusLabel(status, reason string) string {
	if reason == "" {
		return status
	}
	return status + " (" + reason + ")"
}

// scheduleLastRunLabel renders a recurring schedule's LAST RUN cell for the
// list table (e.g. "5m ago (error)", "5m ago (success)", or "-" if never run).
func scheduleLastRunLabel(lastRunAt *time.Time, lastRunStatus string) string {
	if lastRunAt == nil {
		return "-"
	}
	ago := clitime.Ago(*lastRunAt)
	if lastRunStatus != "" {
		return fmt.Sprintf("%s (%s)", ago, lastRunStatus)
	}
	return ago
}

// scheduleHistoryStatusLabel renders an execution history row's STATUS cell,
// appending structured failure reason and retry count when present.
func scheduleHistoryStatusLabel(evt hubclient.ScheduledEvent) string {
	var parts []string
	if evt.FailureReason != "" {
		parts = append(parts, evt.FailureReason)
	}
	if evt.RetryCount > 0 {
		noun := "retries"
		if evt.RetryCount == 1 {
			noun = "retry"
		}
		parts = append(parts, fmt.Sprintf("%d %s", evt.RetryCount, noun))
	}
	if len(parts) == 0 {
		return evt.Status
	}
	return fmt.Sprintf("%s (%s)", evt.Status, strings.Join(parts, ", "))
}

type schedulePayloadSummary struct {
	AgentID         string   `json:"agentId"`
	AgentName       string   `json:"agentName"`
	Message         string   `json:"message"`
	Task            string   `json:"task"`
	Template        string   `json:"template"`
	Command         []string `json:"command"`
	CommandRedacted bool     `json:"commandRedacted"`
}

func parseSchedulePayloadSummary(raw string) schedulePayloadSummary {
	var p schedulePayloadSummary
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &p)
	}
	return p
}

// sanitizeScheduleTableCell strips ANSI escape sequences and control
// characters, replaces line breaks and tabs with spaces, and collapses
// whitespace so untrusted payload fields cannot break tabwriter columns or
// terminal state.
func sanitizeScheduleTableCell(s string) string {
	cleaned := util.StripANSI(s)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func scheduleEventNameCell(name string) string {
	clean := sanitizeScheduleTableCell(name)
	if clean == "" {
		return "-"
	}
	return clean
}

func schedulePayloadTarget(raw string) string {
	p := parseSchedulePayloadSummary(raw)
	target := p.AgentName
	if target == "" {
		target = p.AgentID
	}
	if target == "" {
		target = p.Template
	}
	clean := sanitizeScheduleTableCell(target)
	if clean == "" {
		return "-"
	}
	return clean
}

func schedulePayloadExcerpt(eventType, raw string) string {
	p := parseSchedulePayloadSummary(raw)
	var text string
	switch eventType {
	case "exec":
		if p.CommandRedacted {
			return "<redacted>"
		}
		if len(p.Command) > 0 {
			text = strings.Join(p.Command, " ")
		}
	case "message":
		text = p.Message
	default:
		if p.Task != "" {
			text = p.Task
		} else {
			text = p.Message
		}
	}
	clean := sanitizeScheduleTableCell(text)
	if clean == "" {
		return "-"
	}
	return truncateRunes(clean, scheduleListExcerptMaxRunes, true)
}

func schedulePayloadMatchesAgent(raw, filter string) bool {
	want := strings.TrimSpace(filter)
	if want == "" {
		return true
	}
	p := parseSchedulePayloadSummary(raw)
	if p.AgentName != "" {
		if p.AgentName == want {
			return true
		}
		if wantSlug := api.Slugify(want); wantSlug != "" && api.Slugify(p.AgentName) == wantSlug {
			return true
		}
	}
	return p.AgentID != "" && p.AgentID == want
}
