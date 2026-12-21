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
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const (
	defaultCIMessageSelfBody     = "CI ${event.attributes.conclusion} for ${event.subject} (${event.attributes.app_slug}) ${event.attributes.html_url?}"
	defaultCIMessageSelfQueueTTL = 21600
	maxPresetTriggerNameLen      = 128
)

var (
	triggerPresetListSource string

	triggerPresetApplyName             string
	triggerPresetApplyDescription      string
	triggerPresetApplyFields           []string
	triggerPresetApplyPR               string
	triggerPresetApplyAction           string
	triggerPresetApplyAgent            string
	triggerPresetApplyMessageSelf      bool
	triggerPresetApplyMessage          string
	triggerPresetApplyInterrupt        bool
	triggerPresetApplyWake             bool
	triggerPresetApplyPlain            bool
	triggerPresetApplyDispatch         bool
	triggerPresetApplyDispatchFlags    dispatchAgentFlagValues
	triggerPresetApplyComment          string
	triggerPresetApplyReplyInThread    bool
	triggerPresetApplyEmoji            string
	triggerPresetApplyByAnswer         []string
	triggerPresetApplyDryRun           bool
	triggerPresetApplyStrict           bool
	triggerPresetApplyEnableChatSource bool
)

var triggerPresetCmd = &cobra.Command{
	Use:   "preset",
	Short: "List, inspect, and apply trigger rule presets",
	Long:  `List server-defined trigger rule presets, inspect their field schemas, or compile and apply a preset to create a trigger in the current project.`,
}

var triggerPresetListCmd = &cobra.Command{
	Use:   "list",
	Short: "List available trigger rule presets",
	Long:  `List trigger rule presets registered on the Hub, optionally filtered by event source (for example --source github, --source jira, --source chat, or --source agent_lifecycle).`,
	RunE:  runTriggerPresetList,
}

var triggerPresetShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Show a trigger preset schema and fields",
	Long:  `Display the description, supported action kinds, and configurable field schema for a trigger rule preset.`,
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerPresetShow,
}

var triggerPresetApplyCmd = &cobra.Command{
	Use:   "apply <id>",
	Short: "Compile a trigger preset and create a trigger",
	Long: `Compile a trigger rule preset on the Hub and create a trigger in the current project with the compiled event types, match rules, subject policy, and form state.

Use --dry-run to compile and preview the resulting rule without creating a trigger.

When using a scoped user access token, compiling a preset for a project requires
the project:read scope in addition to trigger:create (and any action-specific
trigger scope).

Examples:
  # Preview the compiled rule for a GitHub slash-command preset
  scion trigger preset apply github.command --field command=review --dry-run

  # Create a message trigger from a preset
  scion trigger preset apply github.command --name pr-review-cmd \
    --field command=review --field on=pull_request \
    --agent lead --message "Handle /review command" --wake

  # Notify lead when a labeled agent stalls (agent_lifecycle preset)
  scion trigger preset apply agent_lifecycle.agent_stalled --name worker-stalled \
    --field label=team=triggers \
    --agent lead --message 'Agent ${event.attributes.agent_slug?} (${event.attributes.agent_id}) stalled' --wake

  # Auto-react to addressed user messages in group chats and enable the group chat source (human-only)
  scion trigger preset apply chat.auto_react --name auto-react-group \
    --field instance=<instance-name> --field conversation_kind=group \
    --enable-chat-source`,
	Args: cobra.ExactArgs(1),
	RunE: runTriggerPresetApply,
}

var triggerPresetHubContextFn = triggerPresetHubContext

func triggerPresetHubContext() (*HubContext, context.Context, context.CancelFunc, error) {
	hubCtx, err := requireHub(projectPath)
	if err != nil {
		return nil, nil, nil, err
	}
	if !isTriggerJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	return hubCtx, ctx, cancel, nil
}

func runTriggerPresetList(cmd *cobra.Command, args []string) error {
	hubCtx, ctx, cancel, err := triggerPresetHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	presets, err := hubCtx.Client.TriggerPresets().List(ctx, strings.TrimSpace(triggerPresetListSource))
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to list trigger presets: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(presets)
	}

	if len(presets) == 0 {
		fmt.Println("No trigger presets found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tSOURCE\tTITLE\tFIELDS")
	for _, p := range presets {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d\n",
			triggerTerminalText(p.ID, false),
			triggerTerminalText(p.Source, false),
			triggerTerminalText(p.Title, false),
			len(p.Fields),
		)
	}
	_ = w.Flush()
	return nil
}

func runTriggerPresetShow(cmd *cobra.Command, args []string) error {
	presetID := strings.TrimSpace(args[0])
	if presetID == "" {
		return newUsageError("preset ID is required")
	}

	hubCtx, ctx, cancel, err := triggerPresetHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	presets, err := hubCtx.Client.TriggerPresets().List(ctx, "")
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to list trigger presets: %w", err))
	}

	var found *hubclient.TriggerPreset
	for i := range presets {
		if presets[i].ID == presetID {
			found = &presets[i]
			break
		}
	}
	if found == nil {
		return fmt.Errorf("trigger preset %q not found", triggerTerminalText(presetID, false))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(found)
	}

	printTriggerPresetDetail(found)
	return nil
}

func printTriggerPresetDetail(p *hubclient.TriggerPreset) {
	fmt.Printf("Preset: %s\n", triggerTerminalText(p.ID, false))
	fmt.Printf("  Title:       %s\n", triggerTerminalText(p.Title, false))
	fmt.Printf("  Source:      %s\n", triggerTerminalText(p.Source, false))
	fmt.Printf("  Version:     %d\n", p.Version)
	if p.Description != "" {
		fmt.Printf("  Description: %s\n", triggerTerminalText(p.Description, true))
	}
	if len(p.ActionKinds) > 0 {
		kinds := make([]string, len(p.ActionKinds))
		for i, k := range p.ActionKinds {
			kinds[i] = triggerTerminalText(k, false)
		}
		fmt.Printf("  Actions:     %s\n", strings.Join(kinds, ", "))
	}
	if len(p.Fields) == 0 {
		fmt.Println("  Fields:      none")
		return
	}
	fmt.Println("  Fields:")
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "    NAME\tTYPE\tREQUIRED\tDEFAULT\tOPTIONS\tHELP")
	for _, f := range p.Fields {
		reqLabel := "no"
		if f.Required {
			reqLabel = "yes"
		}
		defLabel := formatPresetFieldValue(f.Default)
		if defLabel == "" {
			defLabel = "-"
		}
		optLabel := "-"
		if len(f.Enum) > 0 {
			opts := make([]string, len(f.Enum))
			for i, o := range f.Enum {
				opts[i] = triggerTerminalText(o, false)
			}
			optLabel = strings.Join(opts, "|")
		}
		_, _ = fmt.Fprintf(w, "    %s\t%s\t%s\t%s\t%s\t%s\n",
			triggerTerminalText(f.Name, false),
			triggerTerminalText(f.Type, false),
			reqLabel,
			triggerTerminalText(defLabel, false),
			optLabel,
			triggerTerminalText(f.Help, false),
		)
	}
	_ = w.Flush()
}

func formatPresetFieldValue(v any) string {
	if v == nil {
		return ""
	}
	switch typed := v.(type) {
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case []string:
		return formatTriggerQuotedList(typed)
	case []any:
		strs := make([]string, 0, len(typed))
		allStrings := true
		for _, elem := range typed {
			s, ok := elem.(string)
			if !ok {
				allStrings = false
				break
			}
			strs = append(strs, s)
		}
		if allStrings {
			return formatTriggerQuotedList(strs)
		}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(raw)
}

func parseTriggerPresetFields(rawArgs []string, schema *hubclient.TriggerPreset) (map[string]any, error) {
	if len(rawArgs) == 0 {
		return nil, nil
	}
	fieldTypes := map[string]string{}
	if schema != nil {
		for _, f := range schema.Fields {
			fieldTypes[f.Name] = f.Type
		}
	}

	fields := make(map[string]any, len(rawArgs))
	for _, raw := range rawArgs {
		idx := strings.IndexByte(raw, '=')
		if idx <= 0 {
			return nil, newUsageError("invalid --field %q: expected key=value", triggerTerminalText(raw, false))
		}
		key := strings.TrimSpace(raw[:idx])
		val := raw[idx+1:]
		if key == "" {
			return nil, newUsageError("invalid --field %q: field name is required", triggerTerminalText(raw, false))
		}

		switch fieldTypes[key] {
		case "bool":
			parsed, err := strconv.ParseBool(strings.TrimSpace(val))
			if err != nil {
				return nil, newUsageError("invalid boolean value %q for field %q (expected true or false)",
					triggerTerminalText(val, false), triggerTerminalText(key, false))
			}
			fields[key] = parsed
		case "list":
			parsed, err := parsePresetListValue(key, val)
			if err != nil {
				return nil, err
			}
			if existing, ok := fields[key].([]string); ok {
				fields[key] = append(existing, parsed...)
			} else {
				fields[key] = parsed
			}
		default:
			fields[key] = val
		}
	}
	return fields, nil
}

func parsePresetListValue(key, raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}, nil
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		var items []string
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, newUsageError("invalid JSON list for field %q: %v", triggerTerminalText(key, false), err)
		}
		if items == nil {
			items = []string{}
		}
		return items, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		out = append(out, strings.TrimSpace(part))
	}
	return out, nil
}

func effectiveTriggerPresetFields() ([]string, string, error) {
	fields := append([]string(nil), triggerPresetApplyFields...)
	prFlag := strings.TrimSpace(triggerPresetApplyPR)
	var prFromFields string
	for _, raw := range fields {
		idx := strings.IndexByte(raw, '=')
		if idx > 0 && strings.TrimSpace(raw[:idx]) == "pr" {
			prFromFields = strings.TrimSpace(raw[idx+1:])
		}
	}
	if prFlag != "" {
		if prFromFields != "" {
			return nil, "", newUsageError("--pr cannot be used together with --field pr=...")
		}
		fields = append(fields, "pr="+prFlag)
		return fields, prFlag, nil
	}
	return fields, prFromFields, nil
}

func slugifyTriggerNamePart(s string) string {
	lower := strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(lower))
	lastHyphen := false
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastHyphen = false
		} else if !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// defaultMessageSelfTriggerName builds ci-<owner>-<repo>-<n> capped to
// maxPresetTriggerNameLen (128) by truncating <repo> first and never truncating
// the -<n> suffix. Returns "" if prRef is not in <owner>/<repo>#<n> form.
func defaultMessageSelfTriggerName(prRef string) string {
	hashIdx := strings.IndexByte(prRef, '#')
	if hashIdx <= 0 || hashIdx == len(prRef)-1 {
		return ""
	}
	repoPart := prRef[:hashIdx]
	numPart := prRef[hashIdx+1:]
	slashIdx := strings.IndexByte(repoPart, '/')
	if slashIdx <= 0 || slashIdx == len(repoPart)-1 {
		return ""
	}
	ownerSlug := slugifyTriggerNamePart(repoPart[:slashIdx])
	if ownerSlug == "" {
		ownerSlug = "owner"
	}
	repoSlug := slugifyTriggerNamePart(repoPart[slashIdx+1:])
	if repoSlug == "" {
		repoSlug = "repo"
	}

	const prefix = "ci-"
	suffix := "-" + numPart
	full := prefix + ownerSlug + "-" + repoSlug + suffix
	if len(full) <= maxPresetTriggerNameLen {
		return full
	}

	// Truncate <repo> first while keeping prefix, owner, and -<n> intact.
	availRepo := maxPresetTriggerNameLen - len(prefix) - len(ownerSlug) - 1 - len(suffix)
	if availRepo >= 1 {
		trimmedRepo := strings.TrimRight(repoSlug[:min(availRepo, len(repoSlug))], "-")
		if trimmedRepo != "" {
			return prefix + ownerSlug + "-" + trimmedRepo + suffix
		}
	}

	// If owner alone leaves no room for repo, truncate owner while preserving -<n>.
	availOwner := maxPresetTriggerNameLen - len(prefix) - len(suffix)
	if availOwner >= 1 {
		trimmedOwner := strings.TrimRight(ownerSlug[:min(availOwner, len(ownerSlug))], "-")
		if trimmedOwner != "" {
			return prefix + trimmedOwner + suffix
		}
	}

	// Extreme fallback: keep ci-<n> within cap.
	fallback := prefix + numPart
	if len(fallback) > maxPresetTriggerNameLen {
		return fallback[len(fallback)-maxPresetTriggerNameLen:]
	}
	return fallback
}

func resolveTriggerPresetApplyName(prRef string) string {
	name := strings.TrimSpace(triggerPresetApplyName)
	if name != "" {
		return name
	}
	if triggerPresetApplyMessageSelf && prRef != "" {
		return defaultMessageSelfTriggerName(prRef)
	}
	return ""
}

func isTriggerPresetActionOmitted(cmd *cobra.Command) bool {
	if cmd != nil && cmd.Flags().Changed("action") {
		return false
	}
	commentSet := (cmd != nil && cmd.Flags().Changed("comment")) || triggerPresetApplyComment != ""
	if commentSet || triggerPresetApplyDispatch || triggerPresetApplyMessageSelf {
		return false
	}
	rawAction := strings.TrimSpace(triggerPresetApplyAction)
	if rawAction != "" && rawAction != "message" {
		return false
	}
	if _, ok := hasMessageFlagValues(triggerPresetApplyAgent, triggerPresetApplyMessage, triggerPresetApplyInterrupt, triggerPresetApplyWake, triggerPresetApplyPlain); ok {
		return false
	}
	if _, ok := hasDispatchAgentFlagValues(&triggerPresetApplyDispatchFlags); ok {
		return false
	}
	if cmd != nil && (cmd.Flags().Changed("ack-comment") || cmd.Flags().Changed("allow")) {
		return false
	}
	return true
}

func validateTriggerPresetApplyAction(cmd *cobra.Command, dryRun bool) (hubclient.TriggerActionSpec, []string, error) {
	actionExplicit := cmd != nil && cmd.Flags().Changed("action")
	commentExplicit := cmd != nil && cmd.Flags().Changed("comment")
	ackCommentExplicit := cmd != nil && cmd.Flags().Changed("ack-comment")
	commentSet := commentExplicit || triggerPresetApplyComment != ""
	actionOmitted := isTriggerPresetActionOmitted(cmd)

	if triggerPresetApplyReplyInThread && !commentSet {
		return hubclient.TriggerActionSpec{}, nil, newUsageError("--reply-in-thread requires --comment")
	}
	if triggerPresetApplyDispatch && commentSet {
		return hubclient.TriggerActionSpec{}, nil, newUsageError("--dispatch and --comment cannot be used together")
	}

	rawAction := strings.TrimSpace(triggerPresetApplyAction)
	if commentSet {
		if actionExplicit && rawAction != "github.comment" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--comment cannot be used with --action %s", triggerTerminalText(rawAction, false))
		}
		rawAction = "github.comment"
	}
	if triggerPresetApplyDispatch {
		if actionExplicit && rawAction != "dispatch-agent" && rawAction != "dispatch_agent" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--dispatch cannot be used with --action %s", triggerTerminalText(rawAction, false))
		}
		rawAction = "dispatch-agent"
	}
	if triggerPresetApplyMessageSelf {
		if strings.TrimSpace(triggerPresetApplyAgent) != "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--message-self cannot be used with --agent")
		}
		if rawAction == "dispatch-agent" || rawAction == "dispatch_agent" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--message-self cannot be used with --action dispatch-agent")
		}
		if rawAction == "github.comment" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--message-self cannot be used with --action github.comment")
		}
		if rawAction == "" {
			rawAction = "message"
		}
	}
	actionKind, err := normalizeTriggerActionKind(rawAction)
	if err != nil {
		return hubclient.TriggerActionSpec{}, nil, err
	}
	if dryRun {
		if actionKind == "react" || actionOmitted {
			emoji := strings.TrimSpace(triggerPresetApplyEmoji)
			byAnswer, baErr := parseTriggerByAnswerFlags(triggerPresetApplyByAnswer)
			if baErr != nil {
				return hubclient.TriggerActionSpec{}, nil, baErr
			}
			t := actionKind
			if actionOmitted {
				t = ""
			}
			return hubclient.TriggerActionSpec{
				Type:     t,
				Emoji:    emoji,
				ByAnswer: byAnswer,
			}, nil, nil
		}
		return hubclient.TriggerActionSpec{Type: actionKind}, nil, nil
	}

	_, prRef, err := effectiveTriggerPresetFields()
	if err != nil {
		return hubclient.TriggerActionSpec{}, nil, err
	}
	if resolveTriggerPresetApplyName(prRef) == "" {
		return hubclient.TriggerActionSpec{}, nil, newUsageError("--name is required")
	}

	switch actionKind {
	case "dispatch_agent":
		if badFlag, ok := hasMessageFlagValues(triggerPresetApplyAgent, triggerPresetApplyMessage, triggerPresetApplyInterrupt, triggerPresetApplyWake, triggerPresetApplyPlain); ok {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("%s cannot be used with --action dispatch-agent", badFlag)
		}
		if ackCommentExplicit && strings.TrimSpace(triggerPresetApplyDispatchFlags.ackComment) == "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--ack-comment cannot be empty")
		}
		if (cmd != nil && cmd.Flags().Changed("emoji")) || strings.TrimSpace(triggerPresetApplyEmoji) != "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--emoji cannot be used with --action dispatch-agent")
		}
		if (cmd != nil && cmd.Flags().Changed("by-answer")) || len(triggerPresetApplyByAnswer) > 0 {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--by-answer cannot be used with --action dispatch-agent")
		}
		allowExplicit := cmd != nil && cmd.Flags().Changed("allow")
		return buildDispatchAgentActionSpec(&triggerPresetApplyDispatchFlags, allowExplicit)

	case "github.comment":
		if badFlag, ok := hasMessageFlagValues(triggerPresetApplyAgent, triggerPresetApplyMessage, triggerPresetApplyInterrupt, triggerPresetApplyWake, triggerPresetApplyPlain); ok {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("%s cannot be used with --action github.comment", badFlag)
		}
		if badFlag, ok := hasDispatchAgentFlagValues(&triggerPresetApplyDispatchFlags); ok {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("%s cannot be used with --action github.comment", badFlag)
		}
		if ackCommentExplicit {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--ack-comment cannot be used with --action github.comment")
		}
		if (cmd != nil && cmd.Flags().Changed("emoji")) || strings.TrimSpace(triggerPresetApplyEmoji) != "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--emoji cannot be used with --action github.comment")
		}
		if (cmd != nil && cmd.Flags().Changed("by-answer")) || len(triggerPresetApplyByAnswer) > 0 {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--by-answer cannot be used with --action github.comment")
		}
		allowExplicit := cmd != nil && cmd.Flags().Changed("allow")
		return buildGitHubCommentActionSpec(triggerPresetApplyComment, triggerPresetApplyReplyInThread, triggerPresetApplyDispatchFlags.allow, allowExplicit)

	case "react":
		if badFlag, ok := hasMessageFlagValues(triggerPresetApplyAgent, triggerPresetApplyMessage, triggerPresetApplyInterrupt, triggerPresetApplyWake, triggerPresetApplyPlain); ok {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("%s cannot be used with --action react", badFlag)
		}
		if badFlag, ok := hasDispatchAgentFlagValues(&triggerPresetApplyDispatchFlags); ok {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("%s cannot be used with --action react", badFlag)
		}
		if ackCommentExplicit {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--ack-comment cannot be used with --action react")
		}
		if cmd != nil && cmd.Flags().Changed("allow") {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--allow cannot be used with --action react")
		}
		emoji := strings.TrimSpace(triggerPresetApplyEmoji)
		byAnswer, baErr := parseTriggerByAnswerFlags(triggerPresetApplyByAnswer)
		if baErr != nil {
			return hubclient.TriggerActionSpec{}, nil, baErr
		}
		return hubclient.TriggerActionSpec{
			Type:     "react",
			Emoji:    emoji,
			ByAnswer: byAnswer,
		}, nil, nil

	default:
		if actionOmitted {
			emoji := strings.TrimSpace(triggerPresetApplyEmoji)
			byAnswer, baErr := parseTriggerByAnswerFlags(triggerPresetApplyByAnswer)
			if baErr != nil {
				return hubclient.TriggerActionSpec{}, nil, baErr
			}
			return hubclient.TriggerActionSpec{
				Type:     "",
				Emoji:    emoji,
				ByAnswer: byAnswer,
			}, nil, nil
		}
		if badFlag, ok := hasDispatchAgentFlagValues(&triggerPresetApplyDispatchFlags); ok {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("%s cannot be used with --action message", badFlag)
		}
		if ackCommentExplicit {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--ack-comment cannot be used with --action message")
		}
		if cmd != nil && cmd.Flags().Changed("allow") {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--allow cannot be used with --action message")
		}
		if (cmd != nil && cmd.Flags().Changed("emoji")) || strings.TrimSpace(triggerPresetApplyEmoji) != "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--emoji cannot be used with --action message")
		}
		if (cmd != nil && cmd.Flags().Changed("by-answer")) || len(triggerPresetApplyByAnswer) > 0 {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--by-answer cannot be used with --action message")
		}
		if triggerPresetApplyMessageSelf {
			selfID := strings.TrimSpace(os.Getenv("SCION_AGENT_ID"))
			if selfID == "" {
				return hubclient.TriggerActionSpec{}, nil, newUsageError("--message-self requires an agent context")
			}
			msg := triggerPresetApplyMessage
			if strings.TrimSpace(msg) == "" {
				msg = defaultCIMessageSelfBody
			}
			action := hubclient.TriggerActionSpec{
				Type:            "message",
				AgentID:         selfID,
				Message:         msg,
				Interrupt:       triggerPresetApplyInterrupt,
				Wake:            true,
				Plain:           triggerPresetApplyPlain,
				Offline:         "queue",
				QueueTTLSeconds: defaultCIMessageSelfQueueTTL,
			}
			if tmpl, parseErr := triggertemplate.Parse(msg, triggertemplate.SlotMessage); parseErr == nil {
				if untrusted := tmpl.Untrusted(); len(untrusted) > 0 {
					action.UntrustedVars = untrusted
				}
			}
			return action, nil, nil
		}
		agentRef := strings.TrimSpace(triggerPresetApplyAgent)
		if agentRef == "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--agent is required")
		}
		if strings.TrimSpace(triggerPresetApplyMessage) == "" {
			return hubclient.TriggerActionSpec{}, nil, newUsageError("--message is required")
		}
		action := hubclient.TriggerActionSpec{
			Type:      "message",
			Message:   triggerPresetApplyMessage,
			Interrupt: triggerPresetApplyInterrupt,
			Wake:      triggerPresetApplyWake,
			Plain:     triggerPresetApplyPlain,
		}
		if uuid.Validate(agentRef) == nil {
			action.AgentID = agentRef
		} else {
			action.AgentName = agentRef
		}
		return action, nil, nil
	}
}

func resolveTriggerPresetPostCompileAction(
	cmd *cobra.Command,
	compiled *hubclient.CompiledTriggerPreset,
	action hubclient.TriggerActionSpec,
	dryRun bool,
) (hubclient.TriggerActionSpec, error) {
	if action.Type == "" {
		if compiled != nil && compiled.SuggestedAction != nil && compiled.SuggestedAction.Type == "react" {
			action.Type = "react"
		} else if dryRun {
			action.Type = "message"
		} else {
			if (cmd != nil && cmd.Flags().Changed("emoji")) || action.Emoji != "" {
				return hubclient.TriggerActionSpec{}, newUsageError("--emoji cannot be used with --action message")
			}
			if (cmd != nil && cmd.Flags().Changed("by-answer")) || len(action.ByAnswer) > 0 {
				return hubclient.TriggerActionSpec{}, newUsageError("--by-answer cannot be used with --action message")
			}
			return hubclient.TriggerActionSpec{}, newUsageError("--agent is required")
		}
	}
	if action.Type != "react" {
		return action, nil
	}
	if action.Emoji == "" && len(action.ByAnswer) == 0 &&
		compiled != nil && compiled.SuggestedAction != nil && compiled.SuggestedAction.Type == "react" {
		if emoji := strings.TrimSpace(compiled.SuggestedAction.Emoji); emoji != "" {
			action.Emoji = emoji
		}
		if len(compiled.SuggestedAction.ByAnswer) > 0 {
			byAnswer := make(map[string]string, len(compiled.SuggestedAction.ByAnswer))
			for k, v := range compiled.SuggestedAction.ByAnswer {
				byAnswer[k] = v
			}
			action.ByAnswer = byAnswer
		}
	}
	if !dryRun && action.Emoji == "" && len(action.ByAnswer) == 0 {
		return hubclient.TriggerActionSpec{}, newUsageError("--emoji or --by-answer is required for --action react")
	}
	return action, nil
}

func formatTriggerPresetCompileError(err error) error {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	if apiErr.StatusCode == http.StatusForbidden && strings.HasPrefix(apiErr.Message, "Missing required scope:") {
		return fmt.Errorf("%w\nMint the token with project:read in addition to trigger:create", err)
	}
	if len(apiErr.Details) == 0 {
		return err
	}
	rawFields, ok := apiErr.Details["fields"].([]any)
	if !ok || len(rawFields) == 0 {
		return err
	}
	parts := make([]string, 0, len(rawFields))
	for _, raw := range rawFields {
		m, isMap := raw.(map[string]any)
		if !isMap {
			continue
		}
		field := triggerTerminalText(triggerDetailString(m, "field"), false)
		code := triggerTerminalText(triggerDetailString(m, "code"), false)
		msg := triggerTerminalText(triggerDetailString(m, "message"), false)
		switch {
		case field != "" && code != "" && msg != "":
			parts = append(parts, fmt.Sprintf("%s (%s): %s", field, code, msg))
		case field != "" && msg != "":
			parts = append(parts, fmt.Sprintf("%s: %s", field, msg))
		case msg != "":
			parts = append(parts, msg)
		}
	}
	if len(parts) == 0 {
		return err
	}
	cp := *apiErr
	cp.Message = apiErr.Message + ": " + strings.Join(parts, "; ")
	return &cp
}

func buildTriggerCreateRequestFromPreset(
	name, description, sourceKind string,
	compiled *hubclient.CompiledTriggerPreset,
	action hubclient.TriggerActionSpec,
) (*hubclient.CreateTriggerRequest, error) {
	formRaw, err := json.Marshal(compiled.Form)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal compiled preset form: %w", err)
	}
	rules := make([]hubclient.TriggerMatchRuleSpec, len(compiled.Match.Rules))
	for i, r := range compiled.Match.Rules {
		rules[i] = hubclient.TriggerMatchRuleSpec(r)
	}
	types := append([]string(nil), compiled.Match.Types...)
	req := &hubclient.CreateTriggerRequest{
		Name:        strings.TrimSpace(name),
		Description: description,
		Source: hubclient.TriggerSourceSpec{
			Kind: sourceKind,
			ID:   "",
		},
		Match: &hubclient.TriggerMatchSpec{
			Types: types,
			Rules: rules,
			Form:  json.RawMessage(formRaw),
		},
		Action: action,
	}
	if compiled.Subject.Mode != "" || compiled.Subject.Expr != "" || compiled.Subject.CoalesceWindow != "" {
		req.Subject = &hubclient.TriggerSubjectSpec{
			Expr:           compiled.Subject.Expr,
			Mode:           compiled.Subject.Mode,
			CoalesceWindow: compiled.Subject.CoalesceWindow,
		}
	}
	secs, ok, err := presetFormPositiveInt(compiled.Form.Fields, "max_event_age_seconds")
	if err != nil {
		return nil, err
	}
	if ok {
		req.MaxEventAgeSeconds = &secs
	}
	return req, nil
}

// presetFormPositiveInt extracts a positive whole-number integer (<= math.MaxInt32)
// from a compiled preset form field (handling both JSON-decoded float64/json.Number
// and in-memory int/int64 values). Returns (0, false, nil) when absent or nil,
// and an error when present with a non-numeric, fractional, non-positive, or
// out-of-range value.
func presetFormPositiveInt(fields map[string]any, key string) (int, bool, error) {
	if len(fields) == 0 {
		return 0, false, nil
	}
	raw, exists := fields[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case int:
		if v > 0 && v <= math.MaxInt32 {
			return v, true, nil
		}
	case int64:
		if v > 0 && v <= math.MaxInt32 {
			return int(v), true, nil
		}
	case float64:
		if v > 0 && v <= math.MaxInt32 && math.Trunc(v) == v {
			return int(v), true, nil
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 && n <= math.MaxInt32 {
			return int(n), true, nil
		}
	}
	return 0, false, fmt.Errorf("compiled preset field %q must be a positive integer <= %d (got %T: %v)", key, math.MaxInt32, raw, raw)
}

const (
	chatAutoReactDiscoveryHint = "Discover available instances with 'scion system-one instances' (project) or 'scion admin system-one instance list' (hub admin)."
	chatEnableAnyDirectHint    = "Hint: direct messages (DMs) were not enabled; enable them separately with 'scion trigger chat enable --direct' once hub.chat_triggers_direct is enabled."
)

type chatSourceEnablePlan struct {
	req       hubclient.PutChatTriggerSourcesRequest
	warning   string
	hint      string
	manualCmd string
}

func isChatPresetID(presetID string) bool {
	dot := strings.IndexByte(presetID, '.')
	return dot > 0 && presetID[:dot] == "chat"
}

func resolveChatSourceEnablePlan(compiled *hubclient.CompiledTriggerPreset, fields map[string]any) chatSourceEnablePlan {
	convKind := ""
	if compiled != nil && compiled.Form.Fields != nil {
		if v, ok := compiled.Form.Fields["conversation_kind"].(string); ok {
			convKind = strings.TrimSpace(strings.ToLower(v))
		}
	}
	if convKind == "" && fields != nil {
		if v, ok := fields["conversation_kind"].(string); ok {
			convKind = strings.TrimSpace(strings.ToLower(v))
		}
	}
	switch convKind {
	case "group":
		return chatSourceEnablePlan{
			req:       hubclient.PutChatTriggerSourcesRequest{Group: chatBoolPtr(true)},
			warning:   chatEnableGroupWarning,
			manualCmd: "scion trigger chat enable --group",
		}
	case "direct":
		return chatSourceEnablePlan{
			req:       hubclient.PutChatTriggerSourcesRequest{Direct: chatBoolPtr(true)},
			warning:   chatEnableDirectWarning,
			manualCmd: "scion trigger chat enable --direct",
		}
	default:
		return chatSourceEnablePlan{
			req:       hubclient.PutChatTriggerSourcesRequest{Group: chatBoolPtr(true)},
			warning:   chatEnableGroupWarning,
			hint:      chatEnableAnyDirectHint,
			manualCmd: "scion trigger chat enable --group",
		}
	}
}

func isAutoReactCompileFieldHintCode(code string) bool {
	switch code {
	case "binding_required", "binding_conflict":
		return true
	default:
		return false
	}
}

func isAutoReactCreateBindingHintError(apiErr *apiclient.APIError) bool {
	if apiErr == nil || apiErr.Code != "invalid_rule" || len(apiErr.Details) == 0 {
		return false
	}
	return triggerDetailString(apiErr.Details, "category") == "binding" &&
		triggerDetailString(apiErr.Details, "dialect") == triggerDialectSystemOne
}

func maybeAddAutoReactInstanceHint(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), chatAutoReactDiscoveryHint) {
		return err
	}
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return err
	}
	matched := isAutoReactCreateBindingHintError(apiErr)
	if !matched && len(apiErr.Details) > 0 {
		if rawFields, ok := apiErr.Details["fields"].([]any); ok {
			for _, raw := range rawFields {
				m, isMap := raw.(map[string]any)
				if !isMap {
					continue
				}
				if isAutoReactCompileFieldHintCode(triggerDetailString(m, "code")) {
					matched = true
					break
				}
			}
		}
	}
	if !matched {
		return err
	}
	return fmt.Errorf("%w\n%s", err, chatAutoReactDiscoveryHint)
}

func printChatSourceNotEnabledNotice(compiled *hubclient.CompiledTriggerPreset, fields map[string]any, reason string) {
	plan := resolveChatSourceEnablePlan(compiled, fields)
	fmt.Printf("Chat trigger source was not enabled (%s); run '%s' to enable it.\n", reason, plan.manualCmd)
}

func runTriggerPresetApply(cmd *cobra.Command, args []string) error {
	presetID := strings.TrimSpace(args[0])
	if presetID == "" {
		return newUsageError("preset ID is required")
	}

	if triggerPresetApplyEnableChatSource {
		if resolveMode() == ModeAgent {
			return newUsageError("--enable-chat-source is not available in agent mode; ask a project administrator to run 'scion trigger chat enable'")
		}
		if !isChatPresetID(presetID) {
			return newUsageError("--enable-chat-source is only valid for chat presets (got %q)", triggerTerminalText(presetID, false))
		}
	}

	action, _, err := validateTriggerPresetApplyAction(cmd, triggerPresetApplyDryRun)
	if err != nil {
		return err
	}

	var (
		hubCtx    *HubContext
		projectID string
		ctx       context.Context
		cancel    context.CancelFunc
	)
	if triggerPresetApplyDryRun {
		hubCtx, ctx, cancel, err = triggerPresetHubContextFn()
		if err != nil {
			return err
		}
		// Best-effort: a linked project lets project-scoped presets resolve
		// server-side fields. Outside a linked project compile statelessly.
		if id, idErr := GetProjectID(hubCtx); idErr == nil {
			projectID = id
		}
	} else {
		hubCtx, projectID, ctx, cancel, err = triggerHubContextFn()
		if err != nil {
			return err
		}
	}
	defer cancel()

	// Fetch preset schemas from the server to coerce typed --field values and
	// determine the source kind without hard-coding preset metadata client-side.
	presets, err := hubCtx.Client.TriggerPresets().List(ctx, "")
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to fetch trigger preset schema: %w", err))
	}
	var schema *hubclient.TriggerPreset
	for i := range presets {
		if presets[i].ID == presetID {
			schema = &presets[i]
			break
		}
	}

	effectiveFields, prRef, err := effectiveTriggerPresetFields()
	if err != nil {
		return err
	}
	fields, err := parseTriggerPresetFields(effectiveFields, schema)
	if err != nil {
		return err
	}

	compiled, err := hubCtx.Client.TriggerPresets().Compile(ctx, &hubclient.CompileTriggerPresetRequest{
		Preset:    presetID,
		Fields:    fields,
		ProjectID: projectID,
	})
	if err != nil {
		formatted := formatTriggerPresetCompileError(err)
		if presetID == "chat.auto_react" {
			formatted = maybeAddAutoReactInstanceHint(formatted)
		}
		return wrapHubError(fmt.Errorf("failed to compile trigger preset: %w", formatted))
	}

	action, err = resolveTriggerPresetPostCompileAction(cmd, compiled, action, triggerPresetApplyDryRun)
	if err != nil {
		return err
	}

	if reasons := triggerPresetWideningReasons(compiled, action); len(reasons) > 0 {
		warning := formatTriggerPresetWideningWarning(reasons)
		_, _ = fmt.Fprintln(os.Stderr, warning)
		if triggerPresetApplyStrict {
			return errors.New("preset apply refused by --strict")
		}
	}

	if triggerPresetApplyDryRun {
		if isTriggerJSONOutput() {
			return outputTriggerJSON(compiled)
		}
		printCompiledTriggerPreset(compiled, action)
		if triggerPresetApplyEnableChatSource {
			printChatSourceNotEnabledNotice(compiled, fields, "dry-run")
		}
		return nil
	}

	sourceKind := ""
	if schema != nil {
		sourceKind = strings.TrimSpace(schema.Source)
	}
	if sourceKind == "" {
		if dot := strings.IndexByte(presetID, '.'); dot > 0 {
			sourceKind = presetID[:dot]
		}
	}
	if triggerPresetApplyEnableChatSource && sourceKind != "chat" {
		return newUsageError("--enable-chat-source is only valid for chat presets (got source %q)", triggerTerminalText(sourceKind, false))
	}
	if action.Type == "github.comment" && sourceKind != "github" {
		return newUsageError("--comment requires a github preset (got source %q)", triggerTerminalText(sourceKind, false))
	}
	if action.AckComment != nil && sourceKind != "github" {
		return newUsageError("--ack-comment requires a github preset (got source %q)", triggerTerminalText(sourceKind, false))
	}

	createReq, err := buildTriggerCreateRequestFromPreset(
		resolveTriggerPresetApplyName(prRef),
		triggerPresetApplyDescription,
		sourceKind,
		compiled,
		action,
	)
	if err != nil {
		return err
	}

	created, err := hubCtx.Client.Triggers(projectID).Create(ctx, createReq)
	if err != nil {
		if handled, hErr := handleTriggerProposalSubmitted(err); handled {
			if hErr == nil && triggerPresetApplyEnableChatSource && !isTriggerJSONOutput() {
				printChatSourceNotEnabledNotice(compiled, fields, "submitted for approval")
			}
			return hErr
		}
		formatted := formatTriggerAPIError(err)
		if presetID == "chat.auto_react" {
			formatted = maybeAddAutoReactInstanceHint(formatted)
		}
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to create trigger from preset: %w", formatted))
	}

	var enabledPlan *chatSourceEnablePlan
	var updatedSources *hubclient.ChatTriggerSources
	if triggerPresetApplyEnableChatSource {
		plan := resolveChatSourceEnablePlan(compiled, fields)
		updated, putErr := hubCtx.Client.Triggers(projectID).PutChatSources(ctx, plan.req)
		if putErr != nil {
			return fmt.Errorf(
				"trigger %q (%s) was created, but the chat trigger source was not enabled: %w\nRun '%s' to enable it",
				triggerTerminalText(created.Name, false),
				triggerTerminalText(created.ID, false),
				putErr,
				plan.manualCmd,
			)
		}
		enabledPlan = &plan
		updatedSources = updated
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(created)
	}

	printCreatedPresetTrigger(created)
	printTriggerAuthoringWarnings(created.Warnings)
	if enabledPlan != nil {
		fmt.Println(enabledPlan.warning)
		if updatedSources != nil {
			fmt.Printf("Chat trigger sources updated: group=%t direct=%t (direct active: %s)\n", updatedSources.Group, updatedSources.Direct, yesNo(updatedSources.DirectActive))
		}
		if enabledPlan.hint != "" {
			fmt.Println(enabledPlan.hint)
		}
	}
	return nil
}

func printCompiledTriggerPreset(c *hubclient.CompiledTriggerPreset, action hubclient.TriggerActionSpec) {
	fmt.Printf("Compiled preset: %s (v%d)\n", triggerTerminalText(c.Form.Preset, false), c.Form.Version)
	types := make([]string, len(c.Match.Types))
	for i, t := range c.Match.Types {
		types[i] = triggerTerminalText(t, false)
	}
	fmt.Printf("  Types:   %s\n", strings.Join(types, ", "))
	if len(c.Match.Rules) == 0 {
		fmt.Println("  Rules:   none (types only)")
	} else {
		fmt.Printf("  Rules:   %d\n", len(c.Match.Rules))
		for i, r := range c.Match.Rules {
			fmt.Printf("    %d/%d [%s] %q\n", i+1, len(c.Match.Rules), triggerTerminalText(r.Dialect, false), r.Expr)
		}
	}
	if c.Subject.Mode != "" || c.Subject.Expr != "" || c.Subject.CoalesceWindow != "" {
		subj := fmt.Sprintf("mode=%s", triggerTerminalText(c.Subject.Mode, false))
		if c.Subject.CoalesceWindow != "" {
			subj += fmt.Sprintf(", coalesce_window=%s", triggerTerminalText(c.Subject.CoalesceWindow, false))
		}
		if c.Subject.Expr != "" {
			subj += fmt.Sprintf(", expr=%q", c.Subject.Expr)
		}
		fmt.Printf("  Subject: %s\n", subj)
	}
	if len(c.Form.Fields) > 0 {
		keys := make([]string, 0, len(c.Form.Fields))
		for k := range c.Form.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Println("  Form:")
		for _, k := range keys {
			fmt.Printf("    %s = %s\n", triggerTerminalText(k, false), triggerTerminalText(formatPresetFieldValue(c.Form.Fields[k]), false))
		}
	}
	if action.Type == "react" && (len(action.ByAnswer) > 0 || action.Emoji != "") {
		fmt.Printf("  Action:  react\n")
		if len(action.ByAnswer) > 0 {
			keys := make([]string, 0, len(action.ByAnswer))
			for k := range action.ByAnswer {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%s", triggerTerminalText(k, false), triggerTerminalText(action.ByAnswer[k], false)))
			}
			fmt.Printf("  Map:     %s\n", strings.Join(parts, ", "))
		}
		if action.Emoji != "" {
			fmt.Printf("  Emoji:   %s\n", triggerTerminalText(action.Emoji, false))
		}
	}
}

func printCreatedPresetTrigger(created *hubclient.Trigger) {
	fmt.Printf("Trigger created: %s\n", triggerTerminalText(created.ID, false))
	fmt.Printf("  Name:    %s\n", triggerTerminalText(created.Name, false))
	if presetLabel := formatTriggerMatchFormLabel(created.Match.Form); presetLabel != "" {
		fmt.Printf("  Preset:  %s\n", triggerTerminalText(presetLabel, false))
	}
	fmt.Printf("  Source:  %s\n", triggerTerminalText(formatTriggerSource(created.Source, 0), false))
	fmt.Printf("  Types:   %s\n", triggerTerminalText(strings.Join(created.Match.Types, ", "), false))
	rules := effectiveTriggerMatchRules(created.Match)
	if len(rules) == 1 {
		fmt.Printf("  Where:   1/1 [%s] %q\n", triggerTerminalText(rules[0].Dialect, false), rules[0].Expr)
	} else if len(rules) > 1 {
		fmt.Println("  Where:")
		for i, r := range rules {
			fmt.Printf("    %d/%d [%s] %q\n", i+1, len(rules), triggerTerminalText(r.Dialect, false), r.Expr)
		}
	}
	if created.Subject.Expr != "" {
		fmt.Printf("  Subject: %q\n", created.Subject.Expr)
	}
	if created.Subject.CoalesceWindow != "" {
		fmt.Printf("  Coalesce: %s\n", triggerTerminalText(created.Subject.CoalesceWindow, false))
	}
	printTriggerActionsSummary(effectiveTriggerActions(created))
	fmt.Printf("  Status:  %s\n", triggerTerminalText(triggerStatusLabel(created.Status, created.StatusReason), false))
}

func formatTriggerMatchFormLabel(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var form struct {
		Preset  string `json:"preset"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(raw, &form); err != nil || form.Preset == "" {
		return ""
	}
	if form.Version > 0 {
		return fmt.Sprintf("%s (v%d)", form.Preset, form.Version)
	}
	return form.Preset
}

// triggerPresetWideningReasons checks whether a compiled preset's effective
// form fields combined with the given action widen trigger eligibility beyond
// trusted defaults:
//   - allowed_associations includes any value beyond OWNER, MEMBER, COLLABORATOR
//   - include_forks is true with a dispatching action (dispatch_agent)
//   - allow_bots is true with a dispatching action (dispatch_agent)
func triggerPresetWideningReasons(compiled *hubclient.CompiledTriggerPreset, action hubclient.TriggerActionSpec) []string {
	if compiled == nil || len(compiled.Form.Fields) == 0 {
		return nil
	}
	var reasons []string
	if extra := wideningAuthorAssociations(compiled.Form.Fields["allowed_associations"]); len(extra) > 0 {
		sanitized := make([]string, len(extra))
		for i, v := range extra {
			sanitized[i] = triggerTerminalText(v, false)
		}
		reasons = append(reasons, fmt.Sprintf("allowed_associations includes %s beyond OWNER, MEMBER, COLLABORATOR", strings.Join(sanitized, ", ")))
	}
	if action.Type == "dispatch_agent" {
		if b, ok := compiled.Form.Fields["include_forks"].(bool); ok && b {
			reasons = append(reasons, "include_forks is enabled with a dispatch_agent action")
		}
		if b, ok := compiled.Form.Fields["allow_bots"].(bool); ok && b {
			reasons = append(reasons, "allow_bots is enabled with a dispatch_agent action")
		}
	}
	if extraApps := wideningListValues(compiled.Form.Fields["apps_any"], map[string]struct{}{
		"github-actions": {},
	}, false); len(extraApps) > 0 {
		sanitized := make([]string, len(extraApps))
		for i, v := range extraApps {
			sanitized[i] = triggerTerminalText(v, false)
		}
		reasons = append(reasons, fmt.Sprintf("apps_any includes %s beyond github-actions", strings.Join(sanitized, ", ")))
	}
	if extraConclusions := wideningListValues(compiled.Form.Fields["conclusions"], map[string]struct{}{
		"success":   {},
		"failure":   {},
		"cancelled": {},
		"timed_out": {},
	}, false); len(extraConclusions) > 0 {
		sanitized := make([]string, len(extraConclusions))
		for i, v := range extraConclusions {
			sanitized[i] = triggerTerminalText(v, false)
		}
		reasons = append(reasons, fmt.Sprintf("conclusions includes %s beyond success, failure, cancelled, timed_out", strings.Join(sanitized, ", ")))
	}
	return reasons
}

func wideningListValues(raw any, defaults map[string]struct{}, upper bool) []string {
	var vals []string
	switch typed := raw.(type) {
	case []string:
		vals = typed
	case []any:
		vals = make([]string, 0, len(typed))
		for _, elem := range typed {
			if s, ok := elem.(string); ok {
				vals = append(vals, s)
			}
		}
	default:
		return nil
	}
	var extra []string
	seen := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		norm := strings.TrimSpace(v)
		if upper {
			norm = strings.ToUpper(norm)
		} else {
			norm = strings.ToLower(norm)
		}
		if norm == "" {
			continue
		}
		if _, ok := defaults[norm]; ok {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		extra = append(extra, norm)
	}
	return extra
}

func wideningAuthorAssociations(raw any) []string {
	return wideningListValues(raw, map[string]struct{}{
		"OWNER":        {},
		"MEMBER":       {},
		"COLLABORATOR": {},
	}, true)
}

func formatTriggerPresetWideningWarning(reasons []string) string {
	return "Warning: trigger preset widens eligibility: " + strings.Join(reasons, "; ")
}

func init() {
	triggerPresetCmd.AddCommand(triggerPresetListCmd)
	triggerPresetCmd.AddCommand(triggerPresetShowCmd)
	triggerPresetCmd.AddCommand(triggerPresetApplyCmd)

	triggerPresetListCmd.Flags().StringVar(&triggerPresetListSource, "source", "", "Filter presets by source kind (for example github, jira)")

	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyName, "name", "", "Trigger name (required unless --dry-run, or --message-self with --pr; use --name to subscribe twice to the same PR)")
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyDescription, "description", "", "Optional trigger description")
	triggerPresetApplyCmd.Flags().StringArrayVar(&triggerPresetApplyFields, "field", nil, "Preset field in key=value form (repeatable)")
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyPR, "pr", "", "Pull request target in <owner>/<repo>#<n> form (shorthand for --field pr=...)")
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyAction, "action", "message", `Action kind ("message", "dispatch-agent", "github.comment", or "react")`)
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyEmoji, "emoji", "", "Emoji glyph or shortcode for --action react")
	triggerPresetApplyCmd.Flags().StringArrayVar(&triggerPresetApplyByAnswer, "by-answer", nil, "Map a choice answer ID to a reaction emoji as <answer>=<emoji> for --action react (repeatable)")
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyAgent, "agent", "", "Target agent name or ID (required for --action message unless --dry-run or --message-self)")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyMessageSelf, "message-self", false, "Send a waking message to the current agent (SCION_AGENT_ID) with offline=queue and 6h queue TTL (wakes if suspended; queues up to 6h if stopped); defaults --name to ci-<owner>-<repo>-<n> when --pr is set (use --name to subscribe twice to the same PR)")
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyMessage, "message", "", "Message delivered to the target agent (required for --action message unless --dry-run or --message-self)")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyInterrupt, "interrupt", false, "Interrupt the target agent")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyWake, "wake", false, "Resume the target agent if suspended when the trigger fires")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyPlain, "plain", false, "Deliver message text without sender prefix")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyDispatch, "dispatch", false, "Shorthand for --action dispatch-agent")
	bindDispatchAgentFlags(triggerPresetApplyCmd.Flags(), &triggerPresetApplyDispatchFlags)
	triggerPresetApplyCmd.Flags().StringVar(&triggerPresetApplyComment, "comment", "", "Post a GitHub comment with this body template (shorthand for --action github.comment; requires a github preset)")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyReplyInThread, "reply-in-thread", false, "Reply under the review comment thread instead of the PR/issue conversation (requires --comment)")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyDryRun, "dry-run", false, "Compile and print the rule without creating a trigger")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyStrict, "strict", false, "Fail if the preset widens eligibility (untrusted author associations, or forks/bots with dispatch-agent)")
	triggerPresetApplyCmd.Flags().BoolVar(&triggerPresetApplyEnableChatSource, "enable-chat-source", false, "After creating a chat trigger, enable the project's matching chat trigger source (human-only; same policy as 'scion trigger chat enable')")
}
