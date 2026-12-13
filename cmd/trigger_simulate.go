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
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

const triggerSimulateMaxPayloadFileBytes = 64 * 1024

var (
	triggerSimulateEventRef      string
	triggerSimulateEndpointRef   string
	triggerSimulateSample        string
	triggerSimulatePayloadFile   string
	triggerSimulateType          string
	triggerSimulateSubject       string
	triggerSimulateTriggers      []string
	triggerSimulateFormat        string
	triggerSimulateIncludeValues bool
)

var triggerSimulateCmd = &cobra.Command{
	Use:   "simulate",
	Short: "Dry-run evaluate project triggers against a stored or synthetic trigger event",
	Long: `Dry-run evaluate a project's triggers against a stored trigger event (--event)
or a synthetic webhook payload (--endpoint) without firing, claiming, or enqueuing any work.

Reports per-candidate match_types results, rule element traces, subject policy
preview, per-action validation and authority checks, and rate/concurrency limit
previews. System One elements are reported as not_evaluated with no model calls.
Use --format json (or --json) to output the raw simulate response DTO.`,
	Args: cobra.NoArgs,
	RunE: runTriggerSimulate,
}

func runTriggerSimulate(cmd *cobra.Command, args []string) error {
	eventRef := strings.TrimSpace(triggerSimulateEventRef)
	endpointRef := strings.TrimSpace(triggerSimulateEndpointRef)
	if (eventRef == "") == (endpointRef == "") {
		if eventRef == "" {
			return newUsageError("either --event or --endpoint is required")
		}
		return newUsageError("--event and --endpoint are mutually exclusive")
	}
	if eventRef != "" && (strings.TrimSpace(triggerSimulateSample) != "" ||
		strings.TrimSpace(triggerSimulatePayloadFile) != "" ||
		strings.TrimSpace(triggerSimulateType) != "" ||
		strings.TrimSpace(triggerSimulateSubject) != "") {
		return newUsageError("--sample, --payload-file, --type, and --subject can only be used with --endpoint")
	}

	format := strings.ToLower(strings.TrimSpace(triggerSimulateFormat))
	if format != "" && format != "text" && format != "json" {
		return newUsageError("invalid --format %q (expected text or json)", triggerSimulateFormat)
	}
	wantJSON := format == "json" || isTriggerJSONOutput()

	var rawPayload json.RawMessage
	if pf := strings.TrimSpace(triggerSimulatePayloadFile); pf != "" {
		var (
			data []byte
			rErr error
		)
		if pf == "-" {
			data, rErr = io.ReadAll(io.LimitReader(os.Stdin, triggerSimulateMaxPayloadFileBytes+1))
		} else {
			f, oErr := os.Open(pf)
			if oErr != nil {
				return fmt.Errorf("failed to open --payload-file %q: %w", pf, oErr)
			}
			data, rErr = io.ReadAll(io.LimitReader(f, triggerSimulateMaxPayloadFileBytes+1))
			_ = f.Close()
		}
		if rErr != nil {
			return fmt.Errorf("failed to read --payload-file: %w", rErr)
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) > triggerSimulateMaxPayloadFileBytes {
			return newUsageError("payload exceeds maximum size of %d bytes", triggerSimulateMaxPayloadFileBytes)
		}
		if len(trimmed) == 0 || !json.Valid(trimmed) || trimmed[0] != '{' {
			return newUsageError("payload must be a valid JSON object")
		}
		rawPayload = json.RawMessage(trimmed)
	}

	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	simReq := &hubclient.SimulateTriggersRequest{}
	if eventRef != "" {
		fullEventID, rErr := resolveTriggerEventID(ctx, hubCtx, projectID, eventRef)
		if rErr != nil {
			return rErr
		}
		simReq.EventID = fullEventID
	} else {
		fullEndpointID, rErr := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, endpointRef)
		if rErr != nil {
			return rErr
		}
		simReq.Source = &hubclient.TriggerSourceSpec{
			Kind: "webhook",
			ID:   fullEndpointID,
		}
		simReq.Sample = strings.TrimSpace(triggerSimulateSample)
		simReq.Type = strings.TrimSpace(triggerSimulateType)
		simReq.Subject = strings.TrimSpace(triggerSimulateSubject)
		simReq.Payload = rawPayload
	}

	var triggerIDs []string
	for _, rawRef := range triggerSimulateTriggers {
		ref := strings.TrimSpace(rawRef)
		if ref == "" {
			continue
		}
		fullID, rErr := resolveTriggerIDOrName(ctx, hubCtx, projectID, ref)
		if rErr != nil {
			return rErr
		}
		triggerIDs = append(triggerIDs, fullID)
	}
	simReq.TriggerIDs = triggerIDs
	if cmd != nil && cmd.Flags().Changed("include-values") {
		v := triggerSimulateIncludeValues
		simReq.IncludeValues = &v
	}

	resp, err := hubCtx.Client.Triggers(projectID).Simulate(ctx, simReq)
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to simulate triggers: %w", formatTriggerAPIError(err)))
	}

	if wantJSON {
		return outputTriggerJSON(resp)
	}

	printTriggerSimulateResult(resp)
	return nil
}

func printTriggerSimulateResult(resp *hubclient.SimulateTriggersResponse) {
	if resp == nil {
		fmt.Println("No simulate output.")
		return
	}

	evType := triggerTerminalText(resp.Event.Type, false)
	srcKind := triggerTerminalText(resp.Event.Source.Kind, false)
	srcID := triggerTerminalText(resp.Event.Source.ID, false)
	if srcID != "" {
		fmt.Printf("Event: %s (%s:%s)\n", evType, srcKind, srcID)
	} else {
		fmt.Printf("Event: %s (%s)\n", evType, srcKind)
	}
	if resp.Event.ID != "" {
		fmt.Printf("  ID: %s\n", triggerTerminalText(resp.Event.ID, false))
	}
	if resp.Event.Subject != "" {
		fmt.Printf("  Subject: %s\n", triggerTerminalText(resp.Event.Subject, false))
	}
	fmt.Printf("  Budget used: %dms\n", resp.BudgetUsedMs)

	if len(resp.Notes) > 0 {
		fmt.Println("\nNotes:")
		for _, n := range resp.Notes {
			fmt.Printf("  - %s\n", triggerTerminalText(n, false))
		}
	}

	if len(resp.Candidates) == 0 {
		fmt.Println("\nNo candidate triggers matched this event's source.")
		return
	}

	fmt.Printf("\nCandidates (%d):\n", len(resp.Candidates))
	for _, c := range resp.Candidates {
		name := triggerTerminalText(c.Trigger.Name, false)
		id := triggerTerminalText(c.Trigger.ID, false)
		outcome := triggerTerminalText(c.Outcome, false)
		line := fmt.Sprintf("  - %s (%s) [%s]: %s", name, id, triggerTerminalText(c.Trigger.Status, false), outcome)
		if c.Reason != "" {
			line += fmt.Sprintf(" (%s)", triggerTerminalText(c.Reason, false))
		}
		if c.MatchedThrough != "" {
			line += fmt.Sprintf(" through=%s", triggerTerminalText(c.MatchedThrough, false))
		}
		fmt.Println(line)

		if len(c.Elements) > 0 {
			for _, el := range c.Elements {
				elLine := fmt.Sprintf("      #%d [%s] %s (%dms)", el.Index, triggerTerminalText(el.Dialect, false), triggerTerminalText(el.Class, false), el.DurationMs)
				if el.Reason != "" {
					elLine += " reason=" + triggerTerminalText(el.Reason, false)
				}
				fmt.Println(elLine)
			}
		}
		if len(c.Unexecuted) > 0 {
			parts := make([]string, len(c.Unexecuted))
			for i, idx := range c.Unexecuted {
				parts[i] = strconv.Itoa(idx)
			}
			fmt.Printf("      unexecuted: [%s]\n", strings.Join(parts, ", "))
		}
		if c.Subject != nil {
			subLine := fmt.Sprintf("      subject: mode=%s preview=%s", triggerTerminalText(c.Subject.Mode, false), triggerTerminalText(c.Subject.Preview, false))
			if c.Subject.Value != "" {
				subLine += " value=" + triggerTerminalText(c.Subject.Value, false)
			}
			if c.Subject.AgentID != "" {
				subLine += " agent=" + triggerTerminalText(c.Subject.AgentID, false)
			}
			fmt.Println(subLine)
		}
		for _, act := range c.Actions {
			actLine := fmt.Sprintf("      action[%d] %s: validate=%s", act.Index, triggerTerminalText(act.Type, false), triggerTerminalText(act.Validate, false))
			if act.Authority != "" {
				actLine += " authority=" + triggerTerminalText(act.Authority, false)
			}
			if act.Note != "" {
				actLine += " — " + triggerTerminalText(act.Note, false)
			}
			fmt.Println(actLine)
		}
		if c.Limits != nil {
			limParts := make([]string, 0, 2)
			if c.Limits.Rate != "" {
				limParts = append(limParts, "rate="+triggerTerminalText(c.Limits.Rate, false))
			}
			if c.Limits.Concurrency != "" {
				limParts = append(limParts, "concurrency="+triggerTerminalText(c.Limits.Concurrency, false))
			}
			if len(limParts) > 0 {
				fmt.Printf("      limits: %s\n", strings.Join(limParts, " "))
			}
		}
	}
}

func init() {
	triggerCmd.AddCommand(triggerSimulateCmd)
	triggerSimulateCmd.Flags().StringVar(&triggerSimulateEventRef, "event", "", "Stored trigger event ID (or unique prefix) to simulate against")
	triggerSimulateCmd.Flags().StringVar(&triggerSimulateEndpointRef, "endpoint", "", "Webhook endpoint ID or name to synthesize a dry-run event against")
	triggerSimulateCmd.Flags().StringVar(&triggerSimulateSample, "sample", "", "Sample event name offered by the endpoint (used with --endpoint)")
	triggerSimulateCmd.Flags().StringVar(&triggerSimulatePayloadFile, "payload-file", "", "Path to a JSON payload file (or '-' for stdin, max 64 KiB; used with --endpoint)")
	triggerSimulateCmd.Flags().StringVar(&triggerSimulateType, "type", "", "Override synthetic event type (used with --endpoint)")
	triggerSimulateCmd.Flags().StringVar(&triggerSimulateSubject, "subject", "", "Override synthetic event subject (used with --endpoint)")
	triggerSimulateCmd.Flags().StringArrayVar(&triggerSimulateTriggers, "trigger", nil, "Limit simulation to specific trigger ID or name (repeatable)")
	triggerSimulateCmd.Flags().StringVar(&triggerSimulateFormat, "format", "text", "Output format: text or json")
	triggerSimulateCmd.Flags().BoolVar(&triggerSimulateIncludeValues, "include-values", false, "Include event subject/attributes and derived subject values in the response (defaults to true for users, false for agents when omitted)")
}
