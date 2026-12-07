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
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/agentstatus"
)

// Decision prompt flags of scion message (design choices v4, 4.3).
var (
	msgDecisions       string
	msgDecisionsFile   string
	msgDecisionsUpdate bool
	// msgDecisionsPayload is the decisions JSON loaded from --decisions or
	// --decisions-file for this invocation; nil for an ordinary message.
	msgDecisionsPayload json.RawMessage
)

// decisionsStdin is where --decisions-file - reads; tests replace it.
var decisionsStdin io.Reader = os.Stdin

// runDecisionsAskUser is the ask_user side effect after a decision prompt is
// sent from an agent: the same status update as
// `sciontool status ask_user "<summary>"`. Tests replace it.
var runDecisionsAskUser = agentstatus.RunAskUser

// decisionsSummaryMax caps the first question in the ask_user summary.
const decisionsSummaryMax = 120

// Soft length thresholds (in Unicode runes) for decision prompts
// (ptone/scion#8581). Exceeding them prints a warning on stderr pointing to
// the message body for context without blocking the send.
const (
	decisionQuestionSoftMax    = 200
	decisionChoiceLabelSoftMax = 40
)

// decisionLengthWarnings returns soft warnings for any decision question or
// choice label that exceeds the recommended length thresholds. Malformed
// decision elements are ignored so the hub remains the authority on schema
// validation.
func decisionLengthWarnings(payload json.RawMessage) []string {
	if len(payload) == 0 {
		return nil
	}
	var decisions []messages.DecisionInput
	if err := json.Unmarshal(payload, &decisions); err != nil {
		return nil
	}
	var warnings []string
	for i, d := range decisions {
		ref := strings.TrimSpace(d.ID)
		if ref == "" {
			ref = fmt.Sprintf("#%d", i+1)
		}
		if qLen := utf8.RuneCountInString(strings.TrimSpace(d.Question)); qLen > decisionQuestionSoftMax {
			warnings = append(warnings, fmt.Sprintf(
				"Warning: decision %s question is %d characters (soft limit %d); keep questions to one short sentence and put background details, links, and caveats in the message body",
				ref, qLen, decisionQuestionSoftMax,
			))
		}
		for j, ch := range d.Choices {
			if lLen := utf8.RuneCountInString(strings.TrimSpace(ch.Label)); lLen > decisionChoiceLabelSoftMax {
				warnings = append(warnings, fmt.Sprintf(
					"Warning: decision %s choice %d label is %d characters (soft limit %d); keep choice labels to a few words and put context in the message body",
					ref, j+1, lLen, decisionChoiceLabelSoftMax,
				))
			}
		}
	}
	return warnings
}

// warnDecisionLengths writes any soft length warnings for payload to w.
func warnDecisionLengths(w io.Writer, payload json.RawMessage) {
	for _, msg := range decisionLengthWarnings(payload) {
		_, _ = fmt.Fprintln(w, msg)
	}
}

// decisionsRequested reports whether this invocation sends decisions.
func decisionsRequested() bool {
	return msgDecisions != "" || msgDecisionsFile != ""
}

// resetDecisionFlags clears the decision flag state (tests reuse the command).
func resetDecisionFlags() {
	msgDecisions, msgDecisionsFile, msgDecisionsUpdate, msgDecisionsPayload = "", "", false, nil
}

// validateDecisionFlags checks the decision flags against each other and the
// recipient, before anything is read or sent. agentTarget and group are
// the recipient kinds a decision prompt may not go to.
func validateDecisionFlags(agentTarget, group bool) error {
	if msgDecisions != "" && msgDecisionsFile != "" {
		return newUsageError("--decisions and --decisions-file are mutually exclusive")
	}
	if !decisionsRequested() {
		if msgDecisionsUpdate && !secretRequestsRequested() {
			return newUsageError("--update is valid only with --decisions, --decisions-file, --secret-request, or --secret-request-file")
		}
		return nil
	}
	if msgDecisionsFile == "-" && msgBodyFile == "-" {
		return newUsageError("--decisions-file - and --body-file - both read stdin; use a file for one of them")
	}
	if agentTarget || group {
		return errors.New("decisions can be sent only to a user or a conversation (user:<email>, @<email>, conv:<id>, #<thread>), not to an agent or a group")
	}
	// The hub ignores --wake for a decision prompt; refuse it here, before
	// anything is read or sent. Both artifact references (--artifact) and
	// file attachments (--attach) are allowed on decision prompts.
	if msgWake {
		return newUsageError("--decisions cannot be combined with --wake")
	}
	if !decisionsSenderIsAgent() {
		return errors.New("decisions can be sent only by an agent; it works inside an agent container (agent mode, with SCION_AGENT_NAME set)")
	}
	return nil
}

// decisionsSenderIsAgent is the one test for "an agent sends this decision
// prompt", used both to refuse a send (validateDecisionFlags) and to run the
// ask_user side effect after one (afterDecisionsSent). It needs both: agent
// mode, which the side effect is for, and SCION_AGENT_NAME, the agent
// identity the prompt is sent as (the hub records it as the asker). Agent
// mode alone would let a send through that has no sender identity; the
// identity alone would mark a non-agent CLI waiting for input.
func decisionsSenderIsAgent() bool {
	return resolveMode() == ModeAgent && os.Getenv("SCION_AGENT_NAME") != ""
}

// validateDecisionLimits enforces the hub's hard decision prompt limits
// (shared from pkg/messages/decisions.go) client-side before sending, returning
// a usage error naming the offending decision. Malformed decision elements are
// left to the hub, which remains the authority on full schema validation.
func validateDecisionLimits(payload json.RawMessage) error {
	var decisions []messages.DecisionInput
	if err := json.Unmarshal(payload, &decisions); err != nil {
		return nil
	}
	if len(decisions) > messages.MaxDecisionsPerMessage {
		return newUsageError("too many decisions: %d (max %d)", len(decisions), messages.MaxDecisionsPerMessage)
	}
	for i, d := range decisions {
		id := strings.TrimSpace(d.ID)
		ref := id
		if ref == "" {
			ref = fmt.Sprintf("#%d", i+1)
		}
		if idLen := utf8.RuneCountInString(id); idLen > messages.MaxDecisionKeyLen {
			return newUsageError("decision %s id is %d characters (max %d)", ref, idLen, messages.MaxDecisionKeyLen)
		}
		if qLen := utf8.RuneCountInString(strings.TrimSpace(d.Question)); qLen > messages.MaxDecisionQuestionLen {
			return newUsageError("decision %s question is %d characters (max %d)", ref, qLen, messages.MaxDecisionQuestionLen)
		}
		if len(d.Choices) > messages.MaxChoicesPerDecision {
			return newUsageError("decision %s has %d choices (max %d)", ref, len(d.Choices), messages.MaxChoicesPerDecision)
		}
		for j, ch := range d.Choices {
			if cidLen := utf8.RuneCountInString(strings.TrimSpace(ch.ID)); cidLen > messages.MaxDecisionKeyLen {
				return newUsageError("decision %s choice %d id is %d characters (max %d)", ref, j+1, cidLen, messages.MaxDecisionKeyLen)
			}
			if lLen := utf8.RuneCountInString(strings.TrimSpace(ch.Label)); lLen > messages.MaxChoiceLabelLen {
				return newUsageError("decision %s choice %d label is %d characters (max %d)", ref, j+1, lLen, messages.MaxChoiceLabelLen)
			}
			if descLen := utf8.RuneCountInString(strings.TrimSpace(ch.Description)); descLen > messages.MaxChoiceDescriptionLen {
				return newUsageError("decision %s choice %d description is %d characters (max %d)", ref, j+1, descLen, messages.MaxChoiceDescriptionLen)
			}
		}
		if d.AllowOther != nil && d.AllowOther.Enabled {
			if olLen := utf8.RuneCountInString(strings.TrimSpace(d.AllowOther.Label)); olLen > messages.MaxChoiceLabelLen {
				return newUsageError("decision %s allow_other label is %d characters (max %d)", ref, olLen, messages.MaxChoiceLabelLen)
			}
			if odLen := utf8.RuneCountInString(strings.TrimSpace(d.AllowOther.Description)); odLen > messages.MaxChoiceDescriptionLen {
				return newUsageError("decision %s allow_other description is %d characters (max %d)", ref, odLen, messages.MaxChoiceDescriptionLen)
			}
			if opLen := utf8.RuneCountInString(strings.TrimSpace(d.AllowOther.Placeholder)); opLen > messages.MaxOtherPlaceholderLen {
				return newUsageError("decision %s allow_other placeholder is %d characters (max %d)", ref, opLen, messages.MaxOtherPlaceholderLen)
			}
		}
	}
	return nil
}

// loadDecisionsPayload reads the decisions JSON, checks that it is a non-empty
// JSON array, and validates the hub's hard limits client-side before sending.
// The hub remains the authority on full schema validation.
func loadDecisionsPayload() (json.RawMessage, error) {
	var raw []byte
	switch {
	case msgDecisions != "":
		raw = []byte(msgDecisions)
	case msgDecisionsFile == "-":
		b, err := io.ReadAll(decisionsStdin)
		if err != nil {
			return nil, fmt.Errorf("reading --decisions-file from stdin: %w", err)
		}
		raw = b
	default:
		b, err := os.ReadFile(msgDecisionsFile)
		if err != nil {
			return nil, fmt.Errorf("reading --decisions-file: %w", err)
		}
		raw = b
	}
	raw = bytes.TrimSpace(raw)
	var probe []json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("--decisions must be a JSON array of decisions: %v", err)
	}
	if len(probe) == 0 {
		return nil, errors.New("--decisions must hold at least one decision")
	}
	payload := json.RawMessage(raw)
	if err := validateDecisionLimits(payload); err != nil {
		return nil, err
	}
	return payload, nil
}

var (
	mdLinkRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	// mdHeadingRe is a heading or quote marker at the start of a line.
	mdHeadingRe = regexp.MustCompile(`(?m)^[ \t]*(?:#{1,6}|>+)[ \t]+`)
	// mdEmphasisRe is a run of emphasis or code markers at a word
	// boundary: after the start, a space or an opening bracket, or before
	// the end, a space or punctuation. A marker inside a word (ship_now)
	// is text.
	mdEmphasisRe = regexp.MustCompile("(^|[\\s(\\[])[*_`~]+|[*_`~]+($|[\\s).,:;!?\\]])")
)

// decisionsSummary is the ask_user message after a decision prompt is sent:
// "Decision needed: <first question as plain text, 120 chars>" plus
// " (+N more)" for further decisions.
func decisionsSummary(payload json.RawMessage) string {
	var decisions []struct {
		Question string `json:"question"`
	}
	_ = json.Unmarshal(payload, &decisions)
	first := ""
	if len(decisions) > 0 {
		first = decisions[0].Question
	}
	first = plainSummaryText(first)
	if utf8.RuneCountInString(first) > decisionsSummaryMax {
		first = string([]rune(first)[:decisionsSummaryMax-1]) + "…"
	}
	summary := "Decision needed: " + first
	if len(decisions) > 1 {
		summary += fmt.Sprintf(" (+%d more)", len(decisions)-1)
	}
	return summary
}

// plainSummaryText is markdown text as one plain line: links become their
// text, and heading, quote, emphasis and code markers go where they mark
// (line starts and word boundaries), so "ship_now" and "PR #12" stay.
func plainSummaryText(s string) string {
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdHeadingRe.ReplaceAllString(s, "")
	// Twice: a marker run can end where the next one starts ("**`x`**").
	for i := 0; i < 2; i++ {
		s = mdEmphasisRe.ReplaceAllString(s, "$1$2")
	}
	return strings.Join(strings.Fields(s), " ")
}

// decisionSendLine is one decision in the text output (design 4.2):
// "D234 v1 (new)", "D1 v2 (new, replaces v1 which was pending)" or
// "D1 v2 (new, replaces v1 which was decided by Pat: yes)".
func decisionSendLine(d hubclient.DecisionSendResult) string {
	if d.Replaced == nil {
		return fmt.Sprintf("%s v%d (new)", d.Key, d.Version)
	}
	state := d.Replaced.Status
	switch {
	case d.Replaced.Answer != "" && d.Replaced.AnsweredBy != "":
		state += " by " + d.Replaced.AnsweredBy + ": " + d.Replaced.Answer
	case d.Replaced.Answer != "":
		state += ": " + d.Replaced.Answer
	}
	return fmt.Sprintf("%s v%d (new, replaces v%d which was %s)", d.Key, d.Version, d.Replaced.Version, state)
}

// printSentDecisions prints one line per decision of a sent prompt, plus any
// notice when --update dropped artifact references from the replaced prompt.
func printSentDecisions(result *hubclient.OutboundMessageResult) {
	if result == nil {
		return
	}
	for _, d := range result.Decisions {
		fmt.Println(decisionSendLine(d))
	}
	if result.DecisionArtifactNotice != "" {
		fmt.Fprintf(os.Stderr, "Note: %s\n", result.DecisionArtifactNotice)
	}
}

// applyDecisionsToOutbound puts the loaded decisions on an outbound request.
// The hub sets the message type of a decision prompt.
func applyDecisionsToOutbound(out *hubclient.OutboundMessageRequest) {
	if msgDecisionsPayload == nil {
		return
	}
	out.Decisions = msgDecisionsPayload
	out.DecisionsUpdate = msgDecisionsUpdate
	out.Type = ""
}

// afterDecisionsSent runs the ask_user side effect after the hub accepted a
// decision prompt, in agent mode only (design 4.9). The status update logs
// its own failures and never fails the send; a refused send (for example
// 400 experiment_disabled) never reaches here.
func afterDecisionsSent() {
	if msgDecisionsPayload == nil || !decisionsSenderIsAgent() {
		return
	}
	runDecisionsAskUser(decisionsSummary(msgDecisionsPayload))
}
