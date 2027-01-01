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
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// cliClientTimezone returns the host's local IANA time zone when running as a
// human CLI user, or "" when running inside an agent container (where the
// sender is an agent, not a person). The Hub uses this only when the user's
// profile has no pinned time zone (ptone/scion#10366).
func cliClientTimezone() string {
	if os.Getenv("SCION_AGENT_NAME") != "" || hubProfileSelected() {
		return ""
	}
	return clitime.DetectLocalIANA()
}

var msgInterrupt bool
var msgAttach []string
var msgWake bool
var msgReplyTo string
var msgBody string
var msgBodyFile string
var msgWait string
var msgWaitEnabled bool
var msgWaitDuration time.Duration
var msgWaitCtx context.Context
var msgProactiveKind string
var msgProactiveTopic string
var msgProactiveState string
var msgProactivePrevRev int64
var msgProactiveSummary string
var msgProactiveDecisionID string
var msgProactiveIdempotencyKey string

func activeMessageWaitContext() context.Context {
	if msgWaitCtx != nil {
		return msgWaitCtx
	}
	return context.Background()
}

// messageSendWaitJSONResult is the single JSON document emitted by
// `scion message <target> ... --wait --format json`. It always includes the
// send response (message ID, mention_results, attachment/artifact warnings,
// decision/secret/command-request IDs) alongside either the delivery projection
// or the wait error, so callers never lose the sent message ID if waiting fails.
type messageSendWaitJSONResult struct {
	Send      any                              `json:"send"`
	Delivery  *hubclient.MessageDeliveryStatus `json:"delivery,omitempty"`
	WaitError string                           `json:"wait_error,omitempty"`
}

// finishMessageSend handles output and optional --wait polling after a
// single-recipient send succeeds. When --wait is not enabled, it produces
// identical output with zero additional Hub calls.
func finishMessageSend(hubCtx *HubContext, messageID string, jsonPayload any, emitNilJSON bool, printText func()) error {
	if !msgWaitEnabled {
		if isJSONOutput() {
			if jsonPayload != nil || emitNilJSON {
				return outputJSON(jsonPayload)
			}
			return nil
		}
		printText()
		return nil
	}

	if !isJSONOutput() {
		printText()
	}

	var st *hubclient.MessageDeliveryStatus
	var timedOut bool
	var waitErr error
	if messageID == "" {
		waitErr = fmt.Errorf("cannot wait for delivery: Hub did not return a message ID")
	} else {
		st, timedOut, waitErr = waitForMessageDelivery(activeMessageWaitContext(), hubCtx.Client, messageID, msgWaitDuration, os.Stderr)
	}

	if isJSONOutput() {
		doc := messageSendWaitJSONResult{
			Send:     jsonPayload,
			Delivery: st,
		}
		if waitErr != nil {
			doc.WaitError = waitErr.Error()
		}
		if err := writeJSONTo(os.Stdout, doc); err != nil {
			return err
		}
		if waitErr != nil {
			msg := fmt.Sprintf("message was sent, but waiting for delivery failed: %v", waitErr)
			if messageID != "" {
				msg = fmt.Sprintf("message %s was sent, but waiting for delivery failed: %v", messageID, waitErr)
			}
			return &deliveryWaitExitError{
				code:     exitCodeDeliveryError,
				msg:      msg,
				reported: true,
			}
		}
		return deliveryWaitResultError(st, timedOut, true)
	}

	if waitErr != nil {
		if messageID != "" {
			return fmt.Errorf("message %s was sent, but waiting for delivery failed: %w", messageID, waitErr)
		}
		return fmt.Errorf("message was sent, but waiting for delivery failed: %w", waitErr)
	}
	return outputAndReturnMessageDeliveryWaitTo(os.Stdout, st, timedOut)
}

// errRawFlagRemoved is returned for any use of the removed --raw flag.
var errRawFlagRemoved = fmt.Errorf("--raw has been removed from 'scion message': raw keystroke delivery through messages is no longer supported; " +
	"send keystrokes with 'scion keys <agent-name> <keystrokes>' instead (see 'scion keys --help')")

// removedFlagErrors maps retired message-command flags to their replacement
// guidance. Each flag remains registered (hidden) so invoking it fails with
// an actionable usage error instead of Cobra's "unknown flag". Tests assert
// that every replacement mentioning a 'scion ...' command resolves against
// rootCmd and every conversation-reference form (@<, conv:, #<) is documented
// in messageCmd.Long.
var removedFlagErrors = []struct {
	Flag    string
	Message string
}{
	{"plain", "plain-text delivery is no longer supported on 'scion message'; plain delivery remains available for triggers ('scion trigger create --plain')"},
	{"notify", "use 'scion notifications subscribe' instead"},
	{"in", "use 'scion schedule create --in' instead"},
	{"at", "use 'scion schedule create --at' instead"},
	{"channel", "address the conversation with conv:<uuid> (see 'scion conversation list'), or use @<agent-name> to message an agent directly"},
	{"thread-id", "address the conversation with conv:<uuid> (see 'scion conversation list')"},
	{"cc", "use group[...] addressing or body @mentions instead"},
}

// checkRemovedMessageFlags returns an actionable usage error if any retired
// flag was passed on cmd.
func checkRemovedMessageFlags(cmd *cobra.Command) error {
	for _, r := range removedFlagErrors {
		if cmd.Flags().Changed(r.Flag) {
			return newUsageError("--%s has been removed from 'scion message'; %s", r.Flag, r.Message)
		}
	}
	return nil
}

// messageToFlagError returns a short targeted hint when a caller passes
// `--to <target>` to `scion message`, without dumping the full usage block.
func messageToFlagError(cmd *cobra.Command) error {
	toVal, _ := cmd.Flags().GetString("to")
	if toVal != "" {
		return newSilentUsageError("'scion message' does not take --to; pass the recipient as the first positional argument: scion message %s <message>", toVal)
	}
	return newSilentUsageError("'scion message' does not take --to; pass the recipient as the first positional argument: scion message <recipient> <message> (e.g. conv:<uuid> or @<agent>)")
}

// messageCmd represents the message command
var messageCmd = &cobra.Command{
	Use:     "message [recipient] <message>",
	Aliases: []string{"msg"},
	Short:   "Send a message to an agent or user",
	Long: `Sends a message to a running agent's harness or to a user's inbox.

Agents: read the scion-messaging skill before sending. It covers what this
help does not: choosing between a conversation and a direct message, who an
@-mention notifies, where to send replies, and how to format messages for users.

Recipients:
  <agent-name>       Send to an agent (default, same as agent:<name>)
  agent:<name>       Send to an agent explicitly
  user:<name>        Send to a user's inbox
  group[a,b,...]     Send to multiple recipients
  @<agent-name>      Send to an agent's conversation (preferred)
  @<email>           Send to a user by email (global DM)
  conv:<uuid>        Send to a conversation by ID
  #<thread>          Send to a named thread

Message body can be provided as:
  - Positional arguments: scion message agent "hello world"
  - File: scion message agent --body-file msg.txt
  - Stdin: echo "hello" | scion message agent -
           (or: scion message agent --body-file -)

For --body-file and stdin, trailing CR/LF characters are trimmed; all other text,
including interior newlines, is sent exactly as read.

Mentions in message body:
  Writing @<agent-name> anywhere in the message body delivers a mention
  notification to that agent (in conversations and direct messages alike).
  With hub.code_span_mentions enabled (on by default), a standalone
  single-token inline code span such as ` + "`@agent-name`" + ` also notifies.
  To reference an agent without notifying it (for example in example text),
  omit @, place it inside a fenced code block, > quote line, or multi-token
  inline code span, or wrap literal backticks in double backticks.

The shell expands backticks and $(...) inside double-quoted arguments before
scion runs, executing them and splicing in their output. To send code or
shell snippets verbatim, use --body-file or stdin with a quoted heredoc:

  scion message my-agent - <<'EOF'
  Run ` + "`make test`" + ` and check $(pwd)
  EOF

A confirmation that a message was "accepted" means the Hub handed it to the
agent's runtime, which buffered it; it does not confirm the agent has read it.

Replying to a specific message (--reply-to <message-id>):
  Works in direct conversations, group conversations, agent-to-agent DMs, and
  Live targets (personal-delegate DMs and voice-delegate:<user-id> proactive
  updates; not with group[...] fan-out). Pass the stored UUID of the message
  being answered: the incoming envelope's message_id (or the id field from
  'scion conversation messages --json'). On Live targets, --reply-to may also
  reference an authorized message from another native chat conversation (thread
  or DM) that both sender and recipient can read, linking the Live reply back
  to the original chat message without copying its text. The Hub validates the
  reference before persisting or delivering and refuses invalid requests
  without storing a row:
    - 400 "reply_to_message_id must be a valid UUID" (malformed value, such as
      a conversation ID or thread name)
    - 403 "reply_to_message_id is not authorized for this conversation"
      (non-Live target: nonexistent message, message in another conversation,
      or one the sender cannot access)
    - 403 "reply_to_message_id is not authorized for this reply"
      (Live target: nonexistent, deleted, non-native, or unauthorized source
      message for sender or recipient)
    - 403 "reply_to_message_id requires a resolved conversation"
    - 400 "cannot reply to a reaction"
  Older CLI builds do not register --reply-to and fail with
  "unknown flag: --reply-to" rather than dropping the flag silently.

Group sends (group[...]) report each recipient's outcome: accepted,
deferred (saved while the agent reincarnates), failed (with the reason), or
unknown (no definite answer: a timeout, a gateway error, or the Hub
reporting delivery as ambiguous, so it may have been delivered). With
--format json the output is an object with the counts, a "results" list, and
a "retry_recipient" naming only the failed recipients, ready to pass back as
the recipient argument (agent:x or user:x for one, group[...] for several).
In the JSON, an accepted recipient has status "delivered" and is counted
under "delivered".

Decision prompts (--decisions or --decisions-file, from an agent to a user or a
conversation) print one line per decision with its key and version. With
--format json the output is the Hub's full send result: message_id and
decisions, plus every other field of an ordinary send.

` + fmt.Sprintf(`  Decision JSON schema (array of 1-%d objects):
    [{"id":"deploy-target","question":"Where should this go?","choices":[{"id":"staging","label":"Staging","description":"Full suite"},"Canary"],"default":"staging","allow_other":false}]

  Fields: question (required), choices (required; %d-%d string labels or
  {"id"?, "label", "description"?} objects), id (optional key), default
  (optional choice id or label), allow_other (optional bool, label string, or
  {"label"?, "description"?, "placeholder"?}).
  Hard limits (checked before sending; Hub is the authority): 1-%d decisions,
  %d-%d choices/decision, id <= %d chars ([A-Za-z0-9_-]{1,%d} with a non-digit,
  or a Hub-assigned number), question <= %d chars, choice label <= %d chars,
  choice description <= %d chars, allow_other placeholder <= %d chars,
  normalized payload <= %d KiB. --attach (at most %d files) and --artifact are
  allowed; --wake is not.`,
		messages.MaxDecisionsPerMessage,
		messages.MinChoicesPerDecision, messages.MaxChoicesPerDecision,
		messages.MaxDecisionsPerMessage,
		messages.MinChoicesPerDecision, messages.MaxChoicesPerDecision,
		messages.MaxDecisionKeyLen, messages.MaxDecisionKeyLen,
		messages.MaxDecisionQuestionLen,
		messages.MaxChoiceLabelLen,
		messages.MaxChoiceDescriptionLen,
		messages.MaxOtherPlaceholderLen,
		messages.MaxDecisionsPayloadBytes/1024,
		messages.MaxAttachments,
	) + `

Keep questions to one short sentence and choice labels to a few words, putting
background details, links, and caveats in the message body; questions over
200 characters or choice labels over 40 characters print a soft warning on
stderr without blocking the send. With --update, only keys included in the new
payload are replaced; to revise an unanswered multi-decision set on a single
card, resend all still-pending keys of that set together.
To retire a decision without a replacement, use scion decisions withdraw.

Secret requests (--secret-request or --secret-request-file, from an agent to a
user or a conversation) ask a human to supply one or more agent-scoped secrets
through the Hub (never in chat). Requests default to type "on_demand" (fetched
explicitly via 'scion secret get --value KEY', never placed in the container);
use type "environment" only when a tool must find the value in its environment
at the next restart, or "file" with a target path under ~/. They print one line
per key with its version (and replaced version when --update replaces a pending
request). With --format json the output is the Hub's full send result. Use
scion secret request list and scion secret request withdraw to inspect or
retire open requests.

Proactive Voice updates (voice-delegate:<user-id>, from an agent to an opted-in
human user; requires hub.voice_mode) record a structured update card without
requiring a prior Voice exchange. Use --proactive-kind (blocker|completion|decision),
optional --proactive-topic, --proactive-state (open|resolved|superseded),
--proactive-prev-revision, --proactive-summary (<=180 chars; defaults to body),
--proactive-decision-id (required for decision), and --proactive-idempotency-key.

Exit codes:
  0  Sent (or delivered when --wait is used). For a group, every recipient was
     accepted or deferred.
  1  Error. Without --wait: not sent (for a group, no recipient received the
     message, so the whole send can be retried). With --wait: if a message ID
     was printed, the message was sent and waiting failed (for example
     hub.message_delivery_status is disabled, a network error occurred, or the
     message was sent to a non-agent recipient whose delivery status is not
     tracked) — check its status rather than resending.
  2  With --wait: delivery failed.
  3  With --wait: delivery unconfirmed (partial). For a group send: partly
     succeeded (some recipients received the message or may have; do not resend
     to the whole group, retry only the recipients listed as failed).
  4  With --wait: timed out while still accepted.
  5  With --wait: settled without live delivery (deferred to catch-up, or not_applicable).

Examples:
  scion message my-agent "Please review the PR"
  scion message @my-agent "Please review the PR"
  scion message @my-agent --reply-to <message-uuid> "Following up on that item"
  scion message user:alice "I need clarification on the auth module"
  scion message "group[agent:reviewer,user:alice,deploy-bot]" "Release v2 is ready"
  scion message my-agent --body-file /path/to/message.txt
  echo "message with backticks" | scion message my-agent -`,
	Args: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("to") {
			return messageToFlagError(cmd)
		}
		// Removed flags: reject here, in argument validation, so the command
		// fails before any hook, project resolution or network call runs.
		if cmd.Flags().Changed("raw") {
			return errRawFlagRemoved
		}
		if err := checkRemovedMessageFlags(cmd); err != nil {
			return err
		}
		if err := checkSpaceSeparatedWaitArg(cmd, args, true); err != nil {
			return err
		}
		// --message/-m or --body-file provides the message, so we only need recipient.
		// With decisions or secret requests the body (the intro above the card) is optional.
		bodyFile, _ := cmd.Flags().GetString("body-file")
		withMessageFlag := cmd.Flags().Changed("message")
		withDecisions := cmd.Flags().Changed("decisions") || cmd.Flags().Changed("decisions-file")
		withSecretRequests := cmd.Flags().Changed("secret-request") || cmd.Flags().Changed("secret-request-file")
		withCommandRequest := cmd.Flags().Changed("command-request")
		if withMessageFlag && bodyFile != "" {
			return fmt.Errorf("--message/-m and --body-file are mutually exclusive")
		}
		if withMessageFlag || bodyFile != "" || withDecisions || withSecretRequests || withCommandRequest {
			if len(args) < 1 {
				return fmt.Errorf("recipient is required")
			}
			if len(args) > 1 && withMessageFlag {
				return fmt.Errorf("--message/-m and positional message arguments are mutually exclusive")
			}
			if len(args) > 1 && bodyFile != "" {
				return fmt.Errorf("--body-file and positional message arguments are mutually exclusive")
			}
			return nil
		}
		if len(args) < 2 {
			return fmt.Errorf("recipient and message are required unless --message/-m or --body-file is used")
		}
		return nil
	},
	ValidArgsFunction: getAgentNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("to") {
			return messageToFlagError(cmd)
		}
		// Refuse removed flags with actionable errors.
		// Broadcasting has been removed — tell callers to address recipients
		// explicitly or use a group conversation instead.
		if cmd.Flags().Changed("broadcast") {
			if resolveMode() == ModeAgent {
				return newUsageError("--broadcast has been removed from 'scion message'; broadcasting is not available in agent mode — address your recipients explicitly (e.g. @agent-name)")
			}
			return newUsageError("--broadcast has been removed; project broadcast has been removed — address recipients explicitly (e.g. @agent-name, group[...]) or use a group conversation")
		}
		if cmd.Flags().Changed("all") {
			if resolveMode() == ModeAgent {
				return newUsageError("--all has been removed from 'scion message'; broadcasting is not available in agent mode — address your recipients explicitly (e.g. @agent-name)")
			}
			return newUsageError("--all has been removed; project broadcast has been removed — address recipients explicitly (e.g. @agent-name, group[...]) or use a group conversation")
		}
		// Guard direct RunE invocations (Cobra runs Args first).
		if err := checkRemovedMessageFlags(cmd); err != nil {
			return err
		}
		// A target-hub profile refuses local-file attachments and
		// agent-only prompt flags before reading any files or sending
		// requests (ptone/scion#7223).
		if err := checkProfileAgentFlags(cmd); err != nil {
			return err
		}

		var agentName string
		var userRecipient string
		var groupRecipients []messages.GroupRecipient
		var convRef *messaging.Reference // S4 conversation reference (conv:, @, #)
		var message string

		{
			if len(args) < 1 {
				return newUsageError("recipient is required")
			}
			recipient := args[0]
			if len(args) > 1 {
				message = strings.Join(args[1:], " ")
			}

			parsedRecip, err := parseRecipientArg(recipient)
			if err != nil {
				return err
			}
			agentName = parsedRecip.agentName
			userRecipient = parsedRecip.userRecipient
			groupRecipients = parsedRecip.group
			convRef = parsedRecip.convRef
		}

		// Validate --message/-m and --body-file conflicts
		withMessageFlag := cmd.Flags().Changed("message")
		if withMessageFlag && msgBodyFile != "" {
			return newUsageError("--message/-m and --body-file are mutually exclusive")
		}
		if withMessageFlag && len(args) > 1 {
			return newUsageError("--message/-m and positional message arguments are mutually exclusive")
		}
		if msgBodyFile != "" && len(args) > 1 {
			return newUsageError("--body-file and positional message arguments are mutually exclusive")
		}

		// Decision prompts (--decisions, --decisions-file, --update) and secret
		// requests (--secret-request, --secret-description, --secret-request-file,
		// --update): checked and read before the body, so -file - owns stdin. The
		// JSON is parsed only for early errors; the hub is the authority.
		msgDecisionsPayload = nil
		msgSecretRequestsPayload = nil
		msgCommandReqPayload = nil
		agentTarget := agentName != "" || (convRef != nil && convRef.Kind == messaging.RefAgent)
		// A #thread ref is always a thread and requires --approver; a conv:<id>
		// ref may be a 1:1 DM (where the hub defaults the approver to the DM's
		// human participant) or a group conversation (where the hub refuses
		// missing --approver), so conv:<id> is resolved server-side.
		threadTarget := convRef != nil && convRef.Kind == messaging.RefThread
		if err := validateDecisionFlags(agentTarget, len(groupRecipients) > 0); err != nil {
			return err
		}
		if err := validateSecretRequestFlags(agentTarget, len(groupRecipients) > 0); err != nil {
			return err
		}
		if err := validateCommandRequestFlags(agentTarget, len(groupRecipients) > 0, threadTarget); err != nil {
			return err
		}
		if decisionsRequested() {
			payload, err := loadDecisionsPayload()
			if err != nil {
				return err
			}
			msgDecisionsPayload = payload
			warnDecisionLengths(os.Stderr, payload)
		}
		if secretRequestsRequested() {
			payload, err := loadSecretRequestsPayload()
			if err != nil {
				return err
			}
			msgSecretRequestsPayload = payload
		}
		if commandRequestRequested() {
			payload, err := loadCommandRequestPayload()
			if err != nil {
				return err
			}
			msgCommandReqPayload = payload
		}

		// Resolve body from --message/-m, --body-file, or stdin
		var err error
		if withMessageFlag {
			message = msgBody
		} else {
			message, err = resolveMessageBody(msgBodyFile, message)
			if err != nil {
				return err
			}
		}
		// ptone/scion#5132: rewrite "@agent:<slug>" mentions to "@<slug>"
		// before sending, so the body renders by convention and the
		// mention extraction below (which reads this same body) resolves
		// the slug. Code spans and quoted lines are left unchanged.
		message = messages.RewriteAgentMentions(message)

		// Ensure we have a message body (optional with decisions, secret requests, or command requests)
		if message == "" && len(msgArtifacts) == 0 && msgDecisionsPayload == nil && msgSecretRequestsPayload == nil && msgCommandReqPayload == nil {
			return fmt.Errorf("message body is empty; provide a message via positional args, --body-file, or pipe to stdin with '-'")
		}

		// Validate --wake restrictions
		if msgWake {
			if userRecipient != "" {
				return newUsageError("--wake cannot be used with user recipients")
			}
		}

		// Validate --wait restrictions before any network call
		waitDur, waitEnabled, err := parseMessageWaitDuration(cmd, msgWait)
		if err != nil {
			return err
		}
		if waitEnabled {
			if len(groupRecipients) > 0 {
				return newUsageError("--wait cannot be used with group[] recipients")
			}
			if userRecipient != "" || (convRef != nil && convRef.Kind == messaging.RefEmail) {
				return newUsageError("--wait cannot be used with user recipients")
			}
		}
		msgWaitEnabled = waitEnabled
		msgWaitDuration = waitDur
		msgWaitCtx = cmdContext(cmd)
		defer func() {
			msgWaitEnabled = false
			msgWaitDuration = 0
			msgWaitCtx = nil
		}()

		// Validate attachments
		if len(msgAttach) > messages.MaxAttachments {
			return newUsageError("too many attachments: %d (max %d)", len(msgAttach), messages.MaxAttachments)
		}
		if strings.TrimSpace(msgReplyTo) != "" && len(groupRecipients) > 0 {
			return newUsageError("--reply-to cannot be used with group[] recipients")
		}

		// Validate artifact references (ptone/scion#3223). They are carried
		// in message metadata and as URLs in the body.
		artifactRefs, err := parseArtifactFlags(msgArtifacts)
		if err != nil {
			return err
		}
		msgArtifactRefs = artifactRefs
		if len(artifactRefs) > 0 {
			if len(groupRecipients) > 0 {
				return newUsageError("--artifact cannot be used with group[] recipients")
			}
			message = appendArtifactRefsToBody(message, artifactRefs)
		}

		// Cross-project detection: when running as an agent and --project
		// specifies a different project than the sender's own, the --project
		// value is the TARGET project, not the sender's working context.
		// Set up hub context using the agent's own project and capture the
		// target project slug for cross-project resolution.
		//
		// When --project matches the agent's own project (by slug or ID),
		// skip cross-project detection to preserve normal same-project
		// sending — which works even when CPM is disabled. Without this
		// guard, the cross-project resolver would reject at Hub-off before
		// lookup, breaking ordinary same-project sends with explicit --project.
		var crossProjectTarget string
		senderProjectPath := projectPath
		hasAgentTarget := agentName != "" || (convRef != nil && convRef.Kind == messaging.RefAgent)
		if !hubProfileSelected() && hasAgentTarget {
			crossProjectTarget = detectCrossProjectTarget(cmd)
			if crossProjectTarget != "" {
				senderProjectPath = "" // let hub context resolve from agent's own config
			}
		}

		// conv:<id> with explicit --project mismatch in agent mode: reject.
		// The conversation ID already identifies its project context;
		// reinterpreting the sender context via --project would be silently
		// wrong. This intentionally does NOT reuse detectCrossProjectTarget:
		// that helper treats an explicitly empty --project ("") as
		// same-project, but this check must still reject it, matching
		// pre-existing behavior. Under a target-hub profile, --project
		// always names the target project and SCION_AGENT_NAME /
		// SCION_PROJECT belong to the runner's own hub, not the target.
		if !hubProfileSelected() && convRef != nil && convRef.Kind == messaging.RefConversation &&
			os.Getenv("SCION_AGENT_NAME") != "" && cmd.Flags().Changed("project") {
			ownProjectSlug := os.Getenv("SCION_PROJECT")
			ownProjectID := projectkeys.ProjectIDFromEnv(os.Getenv)
			isSameProject := (ownProjectSlug != "" && projectPath == ownProjectSlug) ||
				(ownProjectID != "" && projectPath == ownProjectID)
			if !isSameProject {
				return newUsageError("--project cannot be used with conv: references; the conversation already identifies its project context")
			}
		}

		// Every send goes through the hub. A cross-project send sets up the
		// hub from the sending agent's own project.
		hubCtx, err := requireHub(senderProjectPath)
		if err != nil {
			return err
		}

		warnInvalidBodyConvRefs(message)

		// Attachments: ask the hub where uploads go first (ptone/scion#4596).
		// With "artifact", the files are checked and uploaded for each
		// recipient send, which names them by id; otherwise today's path
		// validation and staging run unchanged.
		msgAttachUpload = nil
		var attachFallback string
		var attachMaxBytes int64
		if len(msgAttach) > 0 {
			toAgent := agentName != "" || (convRef != nil && convRef.Kind == messaging.RefAgent) || groupHasAgent(groupRecipients)
			upload, staged, fallback, maxBytes, err := resolveAttachMode(hubCtx.Client, msgAttach, toAgent)
			if err != nil {
				return err
			}
			msgAttachUpload, msgAttach, attachFallback, attachMaxBytes = upload, staged, fallback, maxBytes
		}

		// Stage attachments to shared volume; once staged, say why they were
		// not uploaded.
		if len(msgAttach) > 0 {
			staged, err := stageAttachmentsWithWarning(msgAttach, attachFallback, attachMaxBytes)
			if err != nil {
				return fmt.Errorf("attachment staging failed: %w", err)
			}
			msgAttach = staged
		}

		// Cross-project agent addressing: intercept @agent and bare agent
		// names BEFORE the generic convRef dispatch. When crossProjectTarget
		// is set, both forms route through the cross-project send path.
		if crossProjectTarget != "" {
			if convRef != nil && convRef.Kind == messaging.RefAgent {
				return sendCrossProjectMessage(hubCtx, crossProjectTarget, convRef.Value, message, msgInterrupt, msgWake, msgAttach)
			}
			if agentName != "" {
				return sendCrossProjectMessage(hubCtx, crossProjectTarget, agentName, message, msgInterrupt, msgWake, msgAttach)
			}
		}

		// Conversation-reference messages: resolve and send via Hub
		if convRef != nil {
			return sendMessageViaConversation(hubCtx, convRef, message, msgInterrupt, msgWake, msgAttach)
		}

		// Group-targeted messages: fan out to each recipient
		if len(groupRecipients) > 0 {
			return sendGroupMessageViaHub(hubCtx, groupRecipients, message, msgInterrupt)
		}

		// User-targeted messages: route to outbound-message endpoint
		if userRecipient != "" {
			return sendOutboundMessageViaHub(hubCtx, userRecipient, message, msgInterrupt)
		}

		return sendMessageViaHub(hubCtx, agentName, message, msgInterrupt, msgWake)
	},
}

// resolveSenderIdentity determines the sender identity string for structured messages.
// In agent context (SCION_AGENT_NAME set), returns "agent:<name>".
// In user context, queries Hub for the current user and returns "user:<displayName>".
func resolveSenderIdentity(hubCtx *HubContext) string {
	// Agent context (never under a target-hub profile, where the caller is
	// the profile's --as test user identity on the target hub).
	if !hubCtx.profileLocalOnly() {
		if agentName := os.Getenv("SCION_AGENT_NAME"); agentName != "" {
			return "agent:" + agentName
		}
	}

	// User context — try to resolve from Hub
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	user, err := hubCtx.Client.Auth().Me(ctx)
	if err == nil && user != nil {
		name := user.DisplayName
		if name == "" {
			name = user.Email
		}
		if name != "" {
			return "user:" + name
		}
	}

	return "user:unknown"
}

// buildStructuredMessage constructs a StructuredMessage from CLI parameters.
func buildStructuredMessage(sender, recipient, message string, attachments []string, urgent bool) *messages.StructuredMessage {
	msg := messages.NewInstruction(sender, recipient, message)
	msg.Urgent = urgent
	if len(attachments) > 0 {
		msg.Attachments = attachments
	}
	msg.Metadata = artifactRefsMetadata(msgArtifactRefs)
	return msg
}

// receiptSuffix renders the send receipt the confirmations append: the
// conversation the message landed in and the created message's ID, as
// " (conversation <cid>, message <id>)" (ptone/scion#3881). Either part is
// left out when the hub did not report it, and it returns "" when the hub
// reported neither.
func receiptSuffix(messageID, conversationID string) string {
	var parts []string
	if conversationID != "" {
		parts = append(parts, "conversation "+conversationID)
	}
	if messageID != "" {
		parts = append(parts, "message "+messageID)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// hubStatusDeduplicated is the Hub's agent-message status for a send that
// repeats a recent identical one: the Hub returns the earlier message and
// does not dispatch again.
const hubStatusDeduplicated = "deduplicated"

// hubStatusAmbiguous is the Hub's agent-message status (HTTP 202) for a send
// whose dispatch outcome it could not determine.
const hubStatusAmbiguous = "ambiguous"

// agentAcceptedLine renders the confirmation for a single agent send the Hub
// did not defer (ptone/scion#4480). target is the quoted agent, optionally
// with its project. None of the Hub's other statuses ("dispatched",
// "delivered", "delivered_not_persisted", the 202 "ambiguous") confirm that
// the agent received the message: at most the runtime buffered it. So the
// line says "accepted", never "delivered". A deduplicated send says so, so
// it stays distinguishable from a new one, and an ambiguous one says delivery
// is unconfirmed.
func agentAcceptedLine(target string, resp *hubclient.MessageResponse) string {
	note := ""
	if resp != nil {
		switch resp.Status {
		case hubStatusDeduplicated:
			note = " (duplicate of an earlier send)"
		case hubStatusAmbiguous:
			note = " (delivery unconfirmed)"
		}
	}
	return "Message accepted for agent " + target + note + receiptSuffix(messageResponseID(resp), messageResponseConversationID(resp)) + "."
}

// printAgentSendConfirmation prints the last line of a successful single
// agent send. A deferred send (design agent-reincarnate §3.7: the recipient
// is mid-`scion reincarnate`) prints the notice that the message was saved
// to history, not dropped; name is the agent as that notice names it. Every
// other status prints agentAcceptedLine for target.
func printAgentSendConfirmation(name, target string, resp *hubclient.MessageResponse) {
	if resp != nil && resp.Status == "deferred" {
		fmt.Printf("agent %s is reincarnating; message saved to history and will be seen on catch-up%s.\n", name, receiptSuffix(resp.MessageID, resp.ConversationID))
		return
	}
	if resp != nil && resp.Held {
		fmt.Printf("Message accepted; it is held and will be delivered when the agent is ready%s.\n", receiptSuffix(resp.MessageID, resp.ConversationID))
		return
	}
	fmt.Println(agentAcceptedLine(target, resp))
}

// messageResponseID returns the message ID from an agent-message send
// response, or "" when there is no response.
func messageResponseID(resp *hubclient.MessageResponse) string {
	if resp == nil {
		return ""
	}
	return resp.MessageID
}

// messageResponseConversationID returns the conversation an agent send
// landed in, or "" when there is no response or the hub did not report it.
func messageResponseConversationID(resp *hubclient.MessageResponse) string {
	if resp == nil {
		return ""
	}
	return resp.ConversationID
}

// isSendTimeoutError reports whether err represents a client-side request
// timeout (context deadline exceeded or a net.Error with Timeout() == true,
// such as http.Client.Timeout). Hub HTTP error responses (apiclient.APIError)
// return false.
func isSendTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// messagePolicyRejectionJSON is the structured JSON result written to stdout
// when a single-recipient `scion message --json` send is rejected by an
// enforced project message policy (HTTP 422 message_policy_rejected).
type messagePolicyRejectionJSON struct {
	Status      string `json:"status"`
	Delivered   bool   `json:"delivered"`
	Code        string `json:"code"`
	Policy      string `json:"policy,omitempty"`
	Reason      string `json:"reason"`
	Remediation string `json:"remediation,omitempty"`
}

// formatMessagePolicyRejectionLine formats the single-line stdout notice for
// a policy-rejected send so that piped callers (e.g. `| tail -1`) still see
// that the message was not sent.
func formatMessagePolicyRejectionLine(policy, reason string) string {
	policy = strings.TrimSpace(safeTableCell(policy))
	reason = strings.TrimSpace(safeTableCell(reason))
	switch {
	case policy != "" && reason != "":
		return fmt.Sprintf("NOT SENT (policy %s): %s", policy, reason)
	case policy != "":
		return fmt.Sprintf("NOT SENT (policy %s): rejected by message policy", policy)
	case reason != "":
		return fmt.Sprintf("NOT SENT (message policy): %s", reason)
	default:
		return "NOT SENT: rejected by message policy"
	}
}

// emitMessagePolicyRejection writes a policy-rejection notice to out when err
// represents an HTTP 422 message_policy_rejected response from the Hub.
// In text mode it prints a single NOT SENT line; in JSON mode it writes a
// structured messagePolicyRejectionJSON object. Existing stderr error text and
// non-zero exit status are left unchanged by the caller.
func emitMessagePolicyRejection(out io.Writer, err error) {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != apiclient.ErrCodeMessagePolicyRejected {
		return
	}
	policy, _ := apiErr.Details["policy"].(string)
	remediation, _ := apiErr.Details["remediation"].(string)
	reason := strings.TrimSpace(apiErr.Message)

	if isJSONOutput() {
		if reason == "" {
			reason = "rejected by message policy"
		}
		_ = writeJSONTo(out, messagePolicyRejectionJSON{
			Status:      "rejected",
			Delivered:   false,
			Code:        apiErr.Code,
			Policy:      policy,
			Reason:      reason,
			Remediation: remediation,
		})
		return
	}

	_, _ = fmt.Fprintln(out, formatMessagePolicyRejectionLine(policy, reason))
}

// outboundMessageSendError formats a failed outbound-message send. When the
// request timed out on the client, delivery status is unknown because the hub
// may still finish persisting or delivering the message (ptone/scion#9757).
func outboundMessageSendError(recipient string, err error) error {
	if isSendTimeoutError(err) {
		return wrapHubError(fmt.Errorf("timed out waiting for Hub confirmation sending message to %s; delivery status is unknown (the Hub may still deliver it). Check the conversation before resending: %w", recipient, err))
	}
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Code == apiclient.ErrCodeMessageDenied {
			if reason, _ := apiErr.Details["reason"].(string); reason == "sender_not_group_participant" {
				return wrapHubError(fmt.Errorf("not a member of this conversation (%s); message the agent by name (@<agent-name>) instead: %w", recipient, err))
			}
		}
		if strings.HasPrefix(recipient, "conv:") &&
			apiErr.StatusCode == http.StatusBadRequest &&
			apiErr.Code == apiclient.ErrCodeInvalidRequest &&
			apiErr.Message == "conversation_ref could not be resolved" {
			return wrapHubError(fmt.Errorf("not a member of this conversation (%s) or it does not exist; message the agent by name (@<agent-name>) or user (@<email>) instead: %w", recipient, err))
		}
	}
	return wrapHubError(fmt.Errorf("failed to send message to %s: %w", recipient, err))
}

const (
	deletedAgentLookupTimeout  = 5 * time.Second
	deletedAgentLookupMaxPages = 20
)

// lookupDeletedAgent checks whether agentName matches a soft-deleted agent in
// the same project, using the caller's existing project agent list endpoint
// with includeDeleted=true. Because this goes through the same project-scoped
// list authorization the caller already has for `scion list --deleted`, it
// never reveals a deleted agent the caller could not already list. On any
// lookup failure, it returns (zero, false) so the caller falls back to the
// plain not-found error. When multiple soft-deleted records match (for example
// after an agent name was reused), the most recent DeletedAt wins.
func lookupDeletedAgent(ctx context.Context, agentSvc hubclient.AgentService, agentName string) (time.Time, bool) {
	if agentSvc == nil || agentName == "" {
		return time.Time{}, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, deletedAgentLookupTimeout)
	defer cancel()

	targetSlug := api.Slugify(agentName)
	opts := &hubclient.ListAgentsOptions{
		IncludeDeleted: true,
		Page:           apiclient.PageOptions{Limit: 500},
	}

	var latestDeletedAt time.Time
	found := false
	for page := 0; page < deletedAgentLookupMaxPages; page++ {
		resp, err := agentSvc.List(lookupCtx, opts)
		if err != nil || resp == nil {
			break
		}
		for _, a := range resp.Agents {
			if a.DeletedAt.IsZero() {
				continue
			}
			if a.Slug == agentName || a.Name == agentName || (targetSlug != "" && a.Slug == targetSlug) || a.ID == agentName {
				if !found || a.DeletedAt.After(latestDeletedAt) {
					latestDeletedAt = a.DeletedAt
					found = true
				}
			}
		}
		if resp.Page.NextCursor == "" || resp.Page.NextCursor == opts.Page.Cursor {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}
	return latestDeletedAt, found
}

// agentMessageSendErrorWithLookup renders a failed same-project agent-message
// send. When the hub returned 404 agent_not_found, it checks whether the name
// matches a soft-deleted agent in the same project (via includeDeleted=true)
// and reports the deletion time when found; otherwise it falls back to
// agentMessageSendError.
func agentMessageSendErrorWithLookup(ctx context.Context, agentSvc hubclient.AgentService, agentName string, err error) error {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.IsNotFound() && apiErr.Code == apiclient.ErrCodeAgentNotFound {
		if deletedAt, ok := lookupDeletedAgent(ctx, agentSvc, agentName); ok {
			return wrapHubError(fmt.Errorf("agent '%s' was deleted at %s; message not sent: %w", agentName, deletedAt.UTC().Format(time.RFC3339), err))
		}
	}
	return agentMessageSendError(agentName, err)
}

// agentMessageSendError renders a failed agent-message send. A 404 with the
// hub's agent_not_found code means the recipient does not exist (deleted,
// reaped, or misspelled), so the error states that plainly and names the
// agent; the hub's own message is kept as the cause. Other 404s (e.g. a
// stale project ID, "Project not found", or a bare 404 from an older hub or
// a proxy) are not about the agent, so they and all other failures keep the
// generic wording. Both go through wrapHubError, which (for a 404) adds no
// hub-check hint, and Execute prints no Usage block for hub failures; the
// command exits 1.
func agentMessageSendError(agentName string, err error) error {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.IsNotFound() && apiErr.Code == apiclient.ErrCodeAgentNotFound {
		return wrapHubError(fmt.Errorf("agent '%s' not found; message not sent: %w", agentName, err))
	}
	if isSendTimeoutError(err) {
		return wrapHubError(fmt.Errorf("timed out waiting for Hub confirmation sending message to agent '%s'; delivery status is unknown (the Hub may still be waking the agent or delivering the message). Check the conversation before resending: %w", agentName, err))
	}
	return wrapHubError(fmt.Errorf("failed to send message to agent '%s' via Hub: %w", agentName, err))
}

func sendMessageViaHub(hubCtx *HubContext, agentName string, message string, interrupt bool, wake bool) error {
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	// Resolve sender identity for structured messages
	sender := resolveSenderIdentity(hubCtx)

	// Single agent: direct message
	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}
	agentSvc := hubCtx.Client.ProjectAgents(projectID)

	if !isJSONOutput() {
		fmt.Printf("Sending message to agent '%s'...\n", agentName)
	}

	msg := buildStructuredMessage(sender, "agent:"+agentName, message, msgAttach, interrupt)
	// Validate through the new envelope choke point (Phase 7, AC-8).
	if err := messaging.ValidateStructured(msg); err != nil {
		return fmt.Errorf("message validation failed: %w", err)
	}

	// Server-side @mention fan-out: the hub parses the body itself and
	// delivers each mention, so the CLI sends a single request. It still
	// sends an explicit mentions list so a hub that only fans out from the
	// explicit field still delivers it. Filtering self and the primary here
	// matters because such a hub does not exclude the sender.
	mentions := filterMentionNames(
		messages.DedupMentionNames(extractMentions(message)),
		strings.TrimPrefix(sender, "agent:"), agentName)

	attachmentIDs, sendCtx, sendCancel, err := uploadThenWakeSendContext(context.Background())
	if err != nil {
		return err
	}
	defer sendCancel()
	resp, err := agentSvc.SendStructuredMessageWithOptions(sendCtx, agentName, msg, hubclient.SendMessageOptions{
		Interrupt:        interrupt,
		Wake:             wake,
		Mentions:         mentions,
		AttachmentIDs:    attachmentIDs,
		ReplyToMessageID: strings.TrimSpace(msgReplyTo),
		ClientTimezone:   cliClientTimezone(),
	})
	if err != nil {
		emitMessagePolicyRejection(os.Stdout, err)
		return agentMessageSendErrorWithLookup(context.Background(), agentSvc, agentName, err)
	}

	return finishMessageSend(hubCtx, messageResponseID(resp), resp, false, func() {
		// Mention outcomes print before the confirmation so the last line
		// reports the send itself; a skipped mention never means a failed send.
		if resp != nil {
			printMentionResults(resp.MentionResults)
			printArtifactWarning(resp.ArtifactWarning)
		}
		printAgentSendConfirmation(agentName, fmt.Sprintf("'%s'", agentName), resp)
		if resp != nil {
			printAttachmentWarnings(resp.AttachmentWarnings)
		}
	})
}

// sendCrossProjectMessage resolves a target agent in a foreign project and
// sends a message via the non-project-scoped agent message endpoint. The
// sender's authenticated identity is preserved; only target resolution
// crosses the project boundary.
func sendCrossProjectMessage(hubCtx *HubContext, targetProject, agentSlug, message string, interrupt, wake bool, attachments []string) error {
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Step 1: Resolve the target agent in the foreign project.
	result, err := hubCtx.Client.Messaging().ResolveTarget(ctx, targetProject, agentSlug)
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to resolve agent %q in project %q: %w", agentSlug, targetProject, err))
	}
	if result.Agent == nil {
		return fmt.Errorf("agent %q not found in project %q", agentSlug, targetProject)
	}

	if !isJSONOutput() {
		fmt.Printf("Sending cross-project message to agent '%s' in project '%s'...\n", agentSlug, targetProject)
	}

	// Step 2: Build the structured message with the sender's identity.
	sender := resolveSenderIdentity(hubCtx)
	msg := buildStructuredMessage(sender, "agent:"+agentSlug, message, attachments, interrupt)
	if err := messaging.ValidateStructured(msg); err != nil {
		return fmt.Errorf("message validation failed: %w", err)
	}

	// Step 3: Send via the non-project-scoped endpoint using the target's UUID.
	// ProjectAgents("") produces /api/v1/agents/{uuid}/message which bypasses
	// the project-scoped slug lookup and its project isolation check.
	agentSvc := hubCtx.Client.ProjectAgents("")
	attachmentIDs, sendCtx, sendCancel, err := uploadThenWakeSendContext(context.Background())
	if err != nil {
		return err
	}
	defer sendCancel()
	resp, err := agentSvc.SendStructuredMessageWithOptions(sendCtx, result.Agent.ID, msg, hubclient.SendMessageOptions{
		Interrupt:        interrupt,
		Wake:             wake,
		AttachmentIDs:    attachmentIDs,
		ReplyToMessageID: strings.TrimSpace(msgReplyTo),
		ClientTimezone:   cliClientTimezone(),
	})
	if err != nil {
		emitMessagePolicyRejection(os.Stdout, err)
		if isSendTimeoutError(err) {
			return wrapHubError(fmt.Errorf("timed out waiting for Hub confirmation sending cross-project message to agent '%s'; delivery status is unknown (the Hub may still be waking the agent or delivering the message). Check the conversation before resending: %w", agentSlug, err))
		}
		return wrapHubError(fmt.Errorf("failed to send cross-project message to agent '%s': %w", agentSlug, err))
	}

	// The hub fans body @mentions out for this path too, the same as any
	// other agent message; report the results the same way the other send
	// paths do.
	return finishMessageSend(hubCtx, messageResponseID(resp), resp, false, func() {
		if resp != nil {
			printMentionResults(resp.MentionResults)
			printArtifactWarning(resp.ArtifactWarning)
			printAttachmentWarnings(resp.AttachmentWarnings)
		}
		printAgentSendConfirmation(fmt.Sprintf("%s in project '%s'", agentSlug, targetProject), fmt.Sprintf("'%s' in project '%s'", agentSlug, targetProject), resp)
	})
}

// sendMessageViaConversation sends a message to a conversation reference.
//
// DEF-142 P5: the CLI passes conversation_ref in the outbound message request
// and the server resolves it inline (P3), routing through the existing DEF-138
// auth block. This eliminates the two-step resolve-then-send pattern that
// ResolveConversation existed for.
//
// Two dispatch paths remain:
//   - Agent context (SCION_AGENT_NAME set): all ref kinds go via the outbound
//     endpoint with conversation_ref. The server resolves + authorizes.
//   - Human CLI context: only @agent is supported. The message is sent via
//     SendStructuredMessage; the server derives the conversation from
//     sender/recipient principals (DEF-138 Rule 3).
func sendMessageViaConversation(hubCtx *HubContext, ref *messaging.Reference, message string, interrupt bool, wake bool, attachments []string) error {
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	agentSvc := hubCtx.Client.ProjectAgents(projectID)

	// DEF-142 P5: when running in an agent context, send ALL ref kinds via
	// the outbound endpoint with conversation_ref. The server resolves the
	// ref inline (P3) and routes through the existing DEF-138 auth block.
	//
	// CPM cutover (#1693): conv: references now route through the outbound
	// endpoint like @email and #thread, eliminating the duplicate conversation
	// send API path. Wake and attachments are fully supported.
	senderAgent := ""
	if !hubCtx.profileLocalOnly() {
		senderAgent = os.Getenv("SCION_AGENT_NAME")
	}
	if senderAgent != "" {
		// DEF-164: agent-to-agent messages use the structured message
		// endpoint, not the outbound (user-only) endpoint. The outbound
		// handler's resolveAgentDM creates conversation/participant rows
		// before the DEF-152 addressee derivation rejects non-user DMs —
		// routing through SendStructuredMessage avoids both the rejection
		// and the orphan rows.
		if ref.Kind == messaging.RefAgent {
			sender := "agent:" + senderAgent
			agentMsg := buildStructuredMessage(sender, "agent:"+ref.Value, message, attachments, interrupt)
			if err := messaging.ValidateStructured(agentMsg); err != nil {
				return fmt.Errorf("message validation failed: %w", err)
			}
			// Server-side @mention fan-out: no --cc here (not accepted on
			// this path), just the body's @mentions, filtered of the sender
			// and the primary for old-hub compatibility.
			mentions := filterMentionNames(extractMentions(message), senderAgent, ref.Value)
			attachmentIDs, sendCtx, sendCancel, err := uploadThenWakeSendContext(context.Background())
			if err != nil {
				return err
			}
			defer sendCancel()
			resp, err := agentSvc.SendStructuredMessageWithOptions(sendCtx, ref.Value, agentMsg, hubclient.SendMessageOptions{
				Wake:             wake,
				Mentions:         mentions,
				AttachmentIDs:    attachmentIDs,
				ReplyToMessageID: strings.TrimSpace(msgReplyTo),
			})
			if err != nil {
				emitMessagePolicyRejection(os.Stdout, err)
				return agentMessageSendErrorWithLookup(context.Background(), agentSvc, ref.Value, err)
			}
			return finishMessageSend(hubCtx, messageResponseID(resp), resp, false, func() {
				if resp != nil {
					printMentionResults(resp.MentionResults)
					printArtifactWarning(resp.ArtifactWarning)
				}
				printAgentSendConfirmation(ref.Value, fmt.Sprintf("'%s'", ref.Value), resp)
				if resp != nil {
					printAttachmentWarnings(resp.AttachmentWarnings)
				}
			})
		}

		// All non-agent ref kinds (conv:, @email, #thread) route through
		// the outbound endpoint with conversation_ref. The server resolves
		// the ref inline and handles wake, attachments, and auth.
		outMsg := &hubclient.OutboundMessageRequest{
			Msg:              message,
			Type:             "instruction",
			Urgent:           interrupt,
			ConversationRef:  ref.Raw,
			ReplyToMessageID: strings.TrimSpace(msgReplyTo),
			Attachments:      attachments,
			Wake:             wake,
			Metadata:         artifactRefsMetadata(msgArtifactRefs),
		}
		if ref.Kind == messaging.RefEmail {
			outMsg.Recipient = "user:" + ref.Value
		}
		applyDecisionsToOutbound(outMsg)
		applySecretRequestsToOutbound(outMsg)
		applyCommandRequestToOutbound(outMsg)

		// DEF-51 principle: the validated probe must match the sent envelope
		// by construction. Fields the outbound path does not send (Channel,
		// ThreadID) are zero in both outMsg and probe.
		probe := &messages.StructuredMessage{
			Version:     messages.Version,
			Timestamp:   time.Now().UTC().Format(time.RFC3339),
			Sender:      senderAgent,
			Msg:         outMsg.Msg,
			Type:        outMsg.Type,
			Attachments: attachments,
		}
		if ref.Kind == messaging.RefEmail {
			probe.Recipient = outMsg.Recipient
		}
		// A decision, secret-request, or command-request prompt's type and body
		// are the hub's to set (the body may be empty), so only an ordinary
		// message is probed.
		if msgDecisionsPayload == nil && msgSecretRequestsPayload == nil && msgCommandReqPayload == nil {
			if err := messaging.ValidateStructured(probe); err != nil {
				return fmt.Errorf("message validation failed: %w", err)
			}
		}

		ids, sendCtx, sendCancel, err := uploadThenWakeSendContext(context.Background())
		if err != nil {
			return err
		}
		defer sendCancel()
		outMsg.AttachmentIDs = ids
		result, err := agentSvc.SendOutboundMessage(sendCtx, senderAgent, outMsg)
		if err != nil {
			emitMessagePolicyRejection(os.Stdout, err)
			return formatCommandRequestSendError(ref.Raw, err)
		}
		// The hub stored the prompt: mark the agent waiting for input before
		// any optional --wait polling so status updates are not delayed.
		afterDecisionsSent()
		var outMsgID string
		if result != nil {
			outMsgID = result.MessageID
		}
		return finishMessageSend(hubCtx, outMsgID, result, true, func() {
			// apiclient.DecodeResponse returns (nil, nil) on 204 No Content, so
			// result can be nil with a nil err; print the minimal confirmation
			// instead of dereferencing a nil result.
			if result == nil {
				fmt.Printf("Message dispatched to %s.\n", ref.Raw)
				return
			}
			// Mention outcomes first, so the confirmation is the last line.
			printMentionResults(result.MentionResults)
			printArtifactWarning(result.ArtifactWarning)
			printNoAgentWoken(result)
			// Distinguish accepted dispatch from confirmed delivery.
			switch result.Status {
			case "sent":
				fmt.Printf("Message sent to %s%s.\n", ref.Raw, receiptSuffix(result.MessageID, result.ConversationID))
			case "deferred":
				// Design agent-reincarnate §3.7: the recipient is mid-`scion
				// reincarnate`. The message was saved to history, not dropped.
				fmt.Printf("agent %s is reincarnating; message saved to history and will be seen on catch-up%s.\n", ref.Raw, receiptSuffix(result.MessageID, result.ConversationID))
			default:
				fmt.Printf("Message dispatched to %s%s (status: %s).\n", ref.Raw, receiptSuffix(result.MessageID, result.ConversationID), result.Status)
			}
			// A decision or secret-request prompt's items, whatever the status.
			printSentDecisions(result)
			printSentSecretRequests(result)
			printSentCommandRequest(result)
			printAttachmentWarnings(result.AttachmentWarnings)
		})
	}

	// Human CLI context — only @agent is supported without an agent identity.
	// @email, conv:<uuid>, and #<thread> require SCION_AGENT_NAME because the
	// server needs a sender principal to resolve the conversation.
	if ref.Kind == messaging.RefEmail {
		if hubCtx.profileLocalOnly() {
			return fmt.Errorf("@<email> addressing requires an agent identity on the target hub; with a hub profile (%q) the CLI acts as a test user identity", hubCtx.TargetProfile)
		}
		return fmt.Errorf("@<email> addressing requires an agent identity; it works inside an agent container where SCION_AGENT_NAME is set")
	}
	if ref.Kind != messaging.RefAgent {
		if hubCtx.profileLocalOnly() {
			return fmt.Errorf("%s addressing requires an agent identity on the target hub; with a hub profile (%q) the CLI acts as a test user identity", ref.Raw, hubCtx.TargetProfile)
		}
		return fmt.Errorf("%s addressing requires an agent identity; it works inside an agent container where SCION_AGENT_NAME is set", ref.Raw)
	}

	// @agent from human CLI: build and validate, then send via the agent
	// message endpoint. The server derives the conversation from the
	// sender/recipient principals (DEF-138 Rule 3).
	sender := resolveSenderIdentity(hubCtx)
	agentMsg := buildStructuredMessage(sender, "agent:"+ref.Value, message, attachments, interrupt)
	if err := messaging.ValidateStructured(agentMsg); err != nil {
		return fmt.Errorf("message validation failed: %w", err)
	}

	attachmentIDs, sendCtx, sendCancel, err := uploadThenWakeSendContext(context.Background())
	if err != nil {
		return err
	}
	defer sendCancel()
	humanResp, err := agentSvc.SendStructuredMessageWithOptions(sendCtx, ref.Value, agentMsg, hubclient.SendMessageOptions{
		Interrupt:        interrupt,
		Wake:             wake,
		AttachmentIDs:    attachmentIDs,
		ReplyToMessageID: strings.TrimSpace(msgReplyTo),
		ClientTimezone:   cliClientTimezone(),
	})
	if err != nil {
		emitMessagePolicyRejection(os.Stdout, err)
		return agentMessageSendErrorWithLookup(context.Background(), agentSvc, ref.Value, err)
	}
	return finishMessageSend(hubCtx, messageResponseID(humanResp), humanResp, false, func() {
		if humanResp != nil {
			printArtifactWarning(humanResp.ArtifactWarning)
			printAttachmentWarnings(humanResp.AttachmentWarnings)
		}
		printAgentSendConfirmation(ref.Value, fmt.Sprintf("'%s'", ref.Value), humanResp)
	})
}

func sendOutboundMessageViaHub(hubCtx *HubContext, userRecipient string, message string, urgent bool) error {
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	// Determine the sending agent's name. User-targeted messages require an
	// agent identity so the server can attribute and route the message.
	if hubCtx.profileLocalOnly() {
		return fmt.Errorf("user messaging requires an agent identity on the target hub; with a hub profile (%q) the CLI acts as a test user identity", hubCtx.TargetProfile)
	}
	senderAgent := os.Getenv("SCION_AGENT_NAME")
	if senderAgent == "" {
		return fmt.Errorf("user messaging requires an agent identity; it works inside an agent container where SCION_AGENT_NAME is set")
	}

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}
	agentSvc := hubCtx.Client.ProjectAgents(projectID)

	outMsg := &hubclient.OutboundMessageRequest{
		Recipient:        userRecipient,
		Msg:              message,
		Type:             "instruction",
		Urgent:           urgent,
		ReplyToMessageID: strings.TrimSpace(msgReplyTo),
		Attachments:      msgAttach,
		Metadata:         artifactRefsMetadata(msgArtifactRefs),
	}
	applyDecisionsToOutbound(outMsg)
	applySecretRequestsToOutbound(outMsg)
	applyCommandRequestToOutbound(outMsg)
	if strings.HasPrefix(userRecipient, "voice-delegate:") || msgProactiveKind != "" {
		outMsg.Type = ""
		summary := strings.TrimSpace(msgProactiveSummary)
		if summary == "" {
			summary = strings.TrimSpace(message)
		}
		state := strings.TrimSpace(msgProactiveState)
		if state == "" {
			state = "open"
		}
		upd := &hubclient.ProactiveUpdateInput{
			Kind:           strings.TrimSpace(msgProactiveKind),
			Topic:          strings.TrimSpace(msgProactiveTopic),
			State:          state,
			Summary:        summary,
			DecisionID:     strings.TrimSpace(msgProactiveDecisionID),
			IdempotencyKey: strings.TrimSpace(msgProactiveIdempotencyKey),
		}
		if msgProactivePrevRev > 0 {
			v := msgProactivePrevRev
			upd.PreviousRevision = &v
		}
		outMsg.Update = upd
	}

	attachmentIDs, sendCtx, sendCancel, err := uploadThenSendContext(context.Background())
	if err != nil {
		return err
	}
	defer sendCancel()
	outMsg.AttachmentIDs = attachmentIDs
	result, err := agentSvc.SendOutboundMessage(sendCtx, senderAgent, outMsg)
	if err != nil {
		emitMessagePolicyRejection(os.Stdout, err)
		return formatCommandRequestSendError(userRecipient, err)
	}
	// The hub stored the prompt: mark the agent waiting for input before
	// any optional --wait polling so status updates are not delayed.
	afterDecisionsSent()

	var outMsgID string
	if result != nil {
		outMsgID = result.MessageID
	}
	return finishMessageSend(hubCtx, outMsgID, result, false, func() {
		if result != nil {
			printMentionResults(result.MentionResults)
			printArtifactWarning(result.ArtifactWarning)
			printNoAgentWoken(result)
		}
		// #2026: name the conversation the message landed in when the hub
		// reports it, so a send with --channel/--thread-id shows where it went.
		// ptone/scion#3881: also name the created message when the hub
		// reports its ID.
		if result != nil {
			fmt.Printf("Message sent to %s via Hub%s.\n", userRecipient, receiptSuffix(result.MessageID, result.ConversationID))
			printSentDecisions(result)
			printSentSecretRequests(result)
			printSentCommandRequest(result)
		} else {
			fmt.Printf("Message sent to %s via Hub.\n", userRecipient)
		}
		if result != nil {
			printAttachmentWarnings(result.AttachmentWarnings)
		}
	})
}

// Group send result statuses. "delivered", "deferred" and "failed" match the
// Hub's own group[] vocabulary (GroupMessageRecipientResult). "unknown" is
// CLI-only: the request got no definite answer from the Hub (timeout,
// dropped connection, interrupt, gateway error, or the Hub's own
// "ambiguous" outcome), so the message may or may not have reached that
// recipient. "delivered" is kept as the JSON value, but it only means the
// Hub accepted the send for that recipient; the human output says
// "Accepted" (ptone/scion#4480).
const (
	groupStatusDelivered = "delivered"
	groupStatusDeferred  = "deferred"
	groupStatusFailed    = "failed"
	groupStatusUnknown   = "unknown"
)

// exitCodeGroupPartial is the exit status of a group[] send in which at
// least one recipient received the message (or may have) and at least one
// did not (ptone/scion#3510). It is distinct from 1, which a group send
// returns only when no recipient received the message, so a caller can tell
// "safe to retry the whole send" (1) from "retry only the listed failed
// recipients" (3). 2 is skipped because shells and many tools use it for
// command-line misuse.
const exitCodeGroupPartial = 3

// groupRecipientResult is one recipient's outcome in a group[] send.
type groupRecipientResult struct {
	Recipient string `json:"recipient"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	// MessageID is the ID of the message the hub stored for this recipient
	// (ptone/scion#3881), for delivered, deferred and ambiguous (unknown)
	// sends. Empty when the send failed or the hub did not report one.
	MessageID string `json:"message_id,omitempty"`
	// ConversationID is the conversation the hub recorded this recipient's
	// message in, when it reported one.
	ConversationID string `json:"conversation_id,omitempty"`
	// AttachmentWarnings lists attachments the hub could not record on this
	// recipient's copy of the message (ptone/scion#3667).
	AttachmentWarnings []hubclient.AttachmentWarning `json:"attachment_warnings,omitempty"`
}

// retryRecipientArg builds a recipient argument for scion message naming the
// given failed recipients. group[] requires at least two recipients, so a
// single failure is returned as the bare recipient. It returns "" when there
// is nothing to retry.
func retryRecipientArg(failed []string) string {
	switch len(failed) {
	case 0:
		return ""
	case 1:
		return failed[0]
	default:
		return "group[" + strings.Join(failed, ",") + "]"
	}
}

// recipientArg is the parsed form of the recipient argument to scion message.
// Exactly one field is set.
type recipientArg struct {
	agentName     string
	userRecipient string
	group         []messages.GroupRecipient
	convRef       *messaging.Reference // S4 conversation reference (conv:, @, #)
}

// parseRecipientArg classifies the recipient argument to scion message. It is
// the single parser for that argument, so any recipient string the command
// prints for reuse (such as a group send's retry_recipient) must parse here.
func parseRecipientArg(recipient string) (recipientArg, error) {
	// Try parsing as an S4 conversation reference first.
	// This catches conv:<uuid>, @<agent-slug>, @<email>, #<thread>.
	if ref, err := messaging.ParseReference(recipient); err == nil {
		// Normalize @<agent> names to lowercase slugs to match Hub storage
		// (consistent with bare agent names, agent:<name>, and group[...]).
		if ref.Kind == messaging.RefAgent {
			slug := api.Slugify(ref.Value)
			if slug == "" {
				return recipientArg{}, newUsageError("invalid agent reference %q: agent name must contain at least one letter or digit", recipient)
			}
			ref.Value = slug
			ref.Raw = "@" + slug
		}
		// DEF-138: conv:<uuid> and #<thread> are now fully supported.
		// Delivery routing through explicit conversation assertion
		// (P-1..P-3) means the conversation_id survives to the
		// persisting writer. The gate that previously rejected these
		// two kinds is removed.
		return recipientArg{convRef: ref}, nil
	} else if strings.HasPrefix(recipient, "conv:") || strings.HasPrefix(recipient, "#") {
		// Looks like a conversation reference but failed to parse.
		// Parse-failure-denies: fail loudly, do not fall through to legacy paths.
		return recipientArg{}, newUsageError("invalid conversation reference: %w", err)
	} else if strings.HasPrefix(recipient, "@") {
		// @ prefix is exclusively a conversation reference in the new grammar.
		// A bare email without leading @ falls through to the legacy path below.
		return recipientArg{}, newUsageError("invalid conversation reference: %w", err)
	} else if messages.IsGroupRecipient(recipient) {
		parsed, err := messages.ParseGroupRecipient(recipient)
		if err != nil {
			return recipientArg{}, newUsageError("invalid group recipient: %w", err)
		}
		return recipientArg{group: parsed}, nil
	} else if strings.HasPrefix(recipient, "voice-delegate:") {
		return recipientArg{userRecipient: recipient}, nil
	} else if strings.HasPrefix(recipient, "user:") {
		return recipientArg{userRecipient: recipient}, nil
	} else if strings.Contains(recipient, "@") && !strings.HasPrefix(recipient, "agent:") {
		// Legacy bare email — treat as user recipient for backward compat.
		return recipientArg{userRecipient: "user:" + recipient}, nil
	} else {
		// Strip optional "agent:" prefix for backwards compatibility
		return recipientArg{agentName: api.Slugify(strings.TrimPrefix(recipient, "agent:"))}, nil
	}
}

// groupSendResult is the --format json output of a group[] send.
type groupSendResult struct {
	GroupID   string                 `json:"group_id"`
	Total     int                    `json:"total"`
	Delivered int                    `json:"delivered"`
	Deferred  int                    `json:"deferred"`
	Failed    int                    `json:"failed"`
	Unknown   int                    `json:"unknown"`
	Results   []groupRecipientResult `json:"results"`
	// RetryRecipient is a recipient argument naming only the recipients
	// that definitely did not receive the message: the bare recipient
	// (agent:x or user:x) when one failed, group[...] when two or more did.
	// Recipients with status "unknown" are left out: re-sending to them may
	// duplicate.
	RetryRecipient string `json:"retry_recipient,omitempty"`
}

// groupSendError is returned when a group[] send did not reach every
// recipient. Its exit code is exitCodeGroupPartial when any recipient got
// (or may have got) the message, otherwise 1.
type groupSendError struct {
	msg     string
	partial bool
}

func (e *groupSendError) Error() string { return e.msg }

func (e *groupSendError) ExitCode() int {
	if e.partial {
		return exitCodeGroupPartial
	}
	return 1
}

// hubCodeDeliveryFailed is the Hub's error code for a definite dispatch
// failure: the message was persisted and marked failed (HTTP 502).
const hubCodeDeliveryFailed = "delivery_failed"

// classifyGroupSendError maps a per-recipient send error to a result status
// and reason. A Hub error response is a definite failure, and so is the Hub's
// 502 with code delivery_failed (it marked the message failed). Any other
// 502/504 is unknown: one with no Hub error envelope comes from a proxy or
// load balancer and says nothing about delivery, a 502 runtime_error can wrap
// a mid-flight deadline, and a 504 broker_timeout is kept unknown as the
// conservative choice. No response at all (timeout, connection reset,
// interrupt) is also unknown.
func classifyGroupSendError(err error) (string, string) {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusBadGateway && apiErr.Code == hubCodeDeliveryFailed {
			return groupStatusFailed, err.Error()
		}
		if apiErr.StatusCode == http.StatusBadGateway || apiErr.StatusCode == http.StatusGatewayTimeout {
			return groupStatusUnknown, err.Error() + "; it may have been delivered"
		}
		return groupStatusFailed, err.Error()
	}
	return groupStatusUnknown, "no response from Hub: " + err.Error() + "; it may have been delivered"
}

// groupSendHooks are the seams sendGroupMessageViaHubCtx uses for signal
// handling, so tests can drive an interrupt without sending a real signal.
type groupSendHooks struct {
	// fanOutContext derives the context for the per-recipient sends. It is
	// called right before the fan-out starts, and the returned stop function
	// is called as soon as every send has returned.
	fanOutContext func(context.Context) (context.Context, context.CancelFunc)
	// onRecord, if set, is called after each recipient's result is stored.
	onRecord func(groupRecipientResult)
	// onQueued, if set, is called each time a recipient has to wait for a
	// free fan-out slot (see boundedFanOut).
	onQueued func()
}

func sendGroupMessageViaHub(hubCtx *HubContext, recipients []messages.GroupRecipient, message string, interrupt bool) error {
	// An interrupt (Ctrl-C, or a harness timeout's SIGTERM) during the
	// fan-out cancels the in-flight sends instead of killing the process, so
	// the results for recipients already delivered are still reported
	// (ptone/scion#3510). The handler covers only the fan-out: before and
	// after it, a signal keeps its default behaviour and exits at once.
	return sendGroupMessageViaHubCtx(hubCtx, recipients, message, interrupt, groupSendHooks{
		fanOutContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		},
	})
}

func sendGroupMessageViaHubCtx(hubCtx *HubContext, recipients []messages.GroupRecipient, message string, interrupt bool, hooks groupSendHooks) error {
	if !isJSONOutput() {
		PrintUsingHub(hubCtx.Endpoint)
	}

	sender := resolveSenderIdentity(hubCtx)
	groupID := api.NewUUID()

	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}
	agentSvc := hubCtx.Client.ProjectAgents(projectID)

	// Build the recipients string once before the fan-out loop (used for
	// user-recipient metadata and @mention source formatting).
	recipientStrs := make([]string, len(recipients))
	for i, r := range recipients {
		recipientStrs[i] = r.String()
	}
	recipientsStr := messages.FormatGroupRecipients(sender, recipientStrs)

	if !isJSONOutput() {
		fmt.Printf("Sending message to %d recipients...\n", len(recipients))
	}

	// A25.6 F2: the group[] fan-out prints its per-recipient status from the
	// send response, not an assumption. Report-7-gteam-2a: while a target
	// was reincarnating, the human CLI printed "Delivered" for it anyway —
	// the response was discarded. Mirror the single-recipient path's own
	// "Status == deferred" check (see sendMessageViaHub above).

	results := make([]groupRecipientResult, len(recipients))
	// cutShort[i] is set when recipient i's send was stopped by an interrupt
	// (never sent, or cancelled in flight), as opposed to finishing on its own.
	cutShort := make([]bool, len(recipients))

	// record stores one recipient's result and streams a progress line, so
	// a send that is killed outright still leaves the delivered lines behind.
	record := func(idx int, res groupRecipientResult) {
		results[idx] = res
		if hooks.onRecord != nil {
			hooks.onRecord(res)
		}
		if isJSONOutput() {
			return
		}
		switch res.Status {
		case groupStatusDelivered:
			fmt.Printf("  Accepted: %s%s\n", res.Recipient, receiptSuffix(res.MessageID, res.ConversationID))
		case groupStatusDeferred:
			fmt.Printf("  Deferred: %s (agent is reincarnating; saved)%s\n", res.Recipient, receiptSuffix(res.MessageID, res.ConversationID))
		case groupStatusUnknown:
			fmt.Printf("  Unknown: %s: %s\n", res.Recipient, res.Error)
		default:
			fmt.Printf("  Failed: %s: %s\n", res.Recipient, res.Error)
		}
	}

	// The signal handler is installed only for the fan-out (see
	// sendGroupMessageViaHub) and removed as soon as every send returns.
	fanCtx, stopFanOut := hooks.fanOutContext(context.Background())
	defer stopFanOut()

	recordErr := func(idx int, recipStr string, err error) {
		if fanCtx.Err() != nil {
			cutShort[idx] = true
		}
		status, reason := classifyGroupSendError(err)
		record(idx, groupRecipientResult{Recipient: recipStr, Status: status, Error: reason})
	}
	// recordAmbiguous handles the Hub's 202 "ambiguous" outcome: it may or
	// may not have dispatched the message, so it is unknown, not delivered.
	// The attachment warnings are kept: the message was persisted either way.
	recordAmbiguous := func(idx int, recipStr, messageID, conversationID string, warnings []hubclient.AttachmentWarning) {
		record(idx, groupRecipientResult{Recipient: recipStr, Status: groupStatusUnknown,
			Error:              fmt.Sprintf("Hub reported delivery as ambiguous%s; it may have been delivered", receiptSuffix(messageID, conversationID)),
			MessageID:          messageID,
			ConversationID:     conversationID,
			AttachmentWarnings: warnings})
	}

	// An interrupt before a recipient's request was started means it was
	// never sent, so nothing was delivered and it is safe to retry: report it
	// failed (and so in retry_recipient), not unknown. Once the request has
	// started there is no telling whether the Hub acted on it, so a later
	// cancellation is unknown. This covers recipients still queued for a
	// fan-out slot (ptone/scion#3521) as well as ones whose slot was taken
	// just as the interrupt arrived.
	recordNotSent := func(idx int) {
		cutShort[idx] = true
		record(idx, groupRecipientResult{Recipient: recipients[idx].String(), Status: groupStatusFailed,
			Error: "not sent: interrupted before the request was sent"})
	}

	// ptone/scion#3521: at most maxFanOutConcurrency sends are in flight at
	// once; results stay in recipient order because each is stored by index.
	sendOne := func(idx int) {
		recip := recipients[idx]
		recipStr := recip.String()

		if fanCtx.Err() != nil {
			recordNotSent(idx)
			return
		}

		switch recip.Kind {
		case messages.RecipientAgent:
			slug := api.Slugify(recip.Name)
			msg := buildStructuredMessage(sender, "agent:"+slug, message, msgAttach, interrupt)
			msg.Type = messages.TypeGroupSet
			msg.Metadata = map[string]string{"group_id": groupID}
			attachmentIDs, sendCtx, sendCancel, err := uploadThenSendContext(fanCtx)
			if err != nil {
				recordErr(idx, recipStr, err)
				return
			}
			defer sendCancel()
			sendResp, err := agentSvc.SendStructuredMessageWithOptions(sendCtx, slug, msg, hubclient.SendMessageOptions{
				Interrupt: interrupt, AttachmentIDs: attachmentIDs, ClientTimezone: cliClientTimezone(),
			})
			if err != nil {
				recordErr(idx, recipStr, err)
				return
			}
			var warnings []hubclient.AttachmentWarning
			if sendResp != nil {
				warnings = sendResp.AttachmentWarnings
			}
			if sendResp != nil && sendResp.Status == "deferred" {
				record(idx, groupRecipientResult{Recipient: recipStr, Status: groupStatusDeferred, MessageID: sendResp.MessageID, ConversationID: sendResp.ConversationID, AttachmentWarnings: warnings})
				return
			}
			if sendResp != nil && sendResp.Status == "ambiguous" {
				recordAmbiguous(idx, recipStr, sendResp.MessageID, sendResp.ConversationID, warnings)
				return
			}
			record(idx, groupRecipientResult{Recipient: recipStr, Status: groupStatusDelivered, MessageID: messageResponseID(sendResp), ConversationID: messageResponseConversationID(sendResp), AttachmentWarnings: warnings})

		case messages.RecipientUser:
			if hubCtx.profileLocalOnly() {
				record(idx, groupRecipientResult{Recipient: recipStr, Status: groupStatusFailed,
					Error: fmt.Sprintf("sending to users requires an agent identity on the target hub; with a hub profile (%q) the CLI acts as a test user identity", hubCtx.TargetProfile)})
				return
			}
			senderAgent := os.Getenv("SCION_AGENT_NAME")
			if senderAgent == "" {
				record(idx, groupRecipientResult{Recipient: recipStr, Status: groupStatusFailed,
					Error: "sending to users requires agent context (SCION_AGENT_NAME not set)"})
				return
			}
			userRecip := recipStr
			if !strings.HasPrefix(userRecip, "user:") {
				userRecip = "user:" + recip.Name
			}
			outMsg := &hubclient.OutboundMessageRequest{
				Recipient:   userRecip,
				Msg:         message,
				Type:        messages.TypeGroupSet,
				Urgent:      interrupt,
				Attachments: msgAttach,
				Metadata:    map[string]string{"recipients": recipientsStr, "group_id": groupID},
			}
			ids, sendCtx, sendCancel, err := uploadThenSendContext(fanCtx)
			if err != nil {
				recordErr(idx, recipStr, err)
				return
			}
			defer sendCancel()
			outMsg.AttachmentIDs = ids
			outResp, err := agentSvc.SendOutboundMessage(sendCtx, senderAgent, outMsg)
			if err != nil {
				recordErr(idx, recipStr, err)
				return
			}
			var warnings []hubclient.AttachmentWarning
			if outResp != nil {
				warnings = outResp.AttachmentWarnings
			}
			if outResp != nil && outResp.Status == "ambiguous" {
				recordAmbiguous(idx, recipStr, outResp.MessageID, outResp.ConversationID, warnings)
				return
			}
			var outMsgID, outConvID string
			if outResp != nil {
				outMsgID = outResp.MessageID
				outConvID = outResp.ConversationID
			}
			record(idx, groupRecipientResult{Recipient: recipStr, Status: groupStatusDelivered, MessageID: outMsgID, ConversationID: outConvID, AttachmentWarnings: warnings})
		}
	}
	boundedFanOut(fanCtx, len(recipients), maxFanOutConcurrency, hooks.onQueued, sendOne, recordNotSent)
	// signalled must be read before stopFanOut, which cancels fanCtx.
	signalled := fanCtx.Err() != nil
	stopFanOut()

	summary := groupSendResult{GroupID: groupID, Total: len(recipients), Results: results}
	var retryRecips []string
	interrupted := false
	for i, r := range results {
		switch r.Status {
		case groupStatusDelivered:
			summary.Delivered++
		case groupStatusDeferred:
			summary.Deferred++
		case groupStatusUnknown:
			summary.Unknown++
		default:
			summary.Failed++
			retryRecips = append(retryRecips, r.Recipient)
		}
		// Only call the send interrupted if the interrupt actually cut a
		// recipient's send short; a signal that arrives after the last send
		// finished does not change any outcome.
		if cutShort[i] {
			interrupted = true
		}
	}
	summary.RetryRecipient = retryRecipientArg(retryRecips)

	// A25.7 O1: honour --json for group sends the same way the
	// single-recipient paths do. ptone/scion#3510: the JSON is an object
	// with counts and the per-recipient results, and it is written before
	// any error is returned, so a partial send still reports what went out.
	if isJSONOutput() {
		if err := outputJSON(summary); err != nil {
			return err
		}
	}

	// @mention fan-out for group messages: mentioned agents that are
	// not already group recipients receive a TypeMention notification.
	// This runs regardless of partial delivery — mention recipients are
	// independent of the group — but not after an interrupt was received.
	mentionNames := extractMentions(message)
	if len(mentionNames) > 0 && signalled {
		fmt.Fprintln(os.Stderr, "Interrupted: @mention notifications were not sent.")
	}
	if len(mentionNames) > 0 && !signalled {
		// Build a mention source that reflects the group
		mentionSource := "group[" + strings.Join(recipientStrs, ",") + "]"

		// Collect group agent slugs (already receiving the group send) separately
		// from group user handles. Only agent slugs are excluded pre-lookup;
		// user handles are checked only when a mention does not match any
		// project agent, so an agent always wins a handle collision (mirroring
		// hub dropHumanMentionResults).
		groupAgentSlugs := make(map[string]bool)
		groupUserHandles := make(map[string]bool)
		for _, r := range recipients {
			switch r.Kind {
			case messages.RecipientAgent:
				groupAgentSlugs[api.Slugify(r.Name)] = true
			case messages.RecipientUser:
				lower := strings.ToLower(r.Name)
				groupUserHandles[lower] = true
				if at := strings.IndexByte(lower, '@'); at > 0 {
					groupUserHandles[lower[:at]] = true
				}
			}
		}

		// Filter out agents already in the group
		var filtered []string
		for _, name := range mentionNames {
			if !groupAgentSlugs[api.Slugify(name)] {
				filtered = append(filtered, name)
			}
		}

		if len(filtered) > 0 {
			sendMentionMessages(hubCtx, sender, mentionSource, message, filtered, groupUserHandles, agentSvc)
		}
	}

	// The delivery summary (counts plus the per-outcome recipient lists)
	// prints after the mention fan-out so it ends the output; mention notes
	// above it never change the delivery result or the exit code. The
	// per-recipient progress lines printed during the fan-out necessarily
	// come first, since mentions are only sent once the group sends finish.
	if !isJSONOutput() {
		printGroupSendSummary(summary, interrupted)
		printAttachmentWarnings(groupAttachmentWarnings(results))
	}

	// A25.6 F2: a deferred recipient is not a failure (design agent-reincarnate
	// §3.7 — the message is saved for catch-up, not dropped), so it must not
	// trip the partial-failure error below on its own.
	//
	// A25.7 O2: report delivered, deferred and failed counts explicitly, so
	// a real failure is never folded into a "%d/%d delivered" figure.
	//
	// ptone/scion#3510: exit 1 means no recipient received the message (safe
	// to retry the whole send); exitCodeGroupPartial means some did, or may
	// have, so only the listed failed recipients should be retried.
	succeeded := summary.Delivered + summary.Deferred
	if succeeded == len(recipients) {
		return nil
	}
	counts := groupSendCounts(summary)
	if succeeded == 0 && summary.Unknown == 0 {
		return &groupSendError{msg: "group delivery failed: " + counts}
	}
	msg := "group delivery partially failed: " + counts
	if interrupted {
		msg = "group delivery interrupted: " + counts
	}
	if summary.RetryRecipient != "" {
		msg += fmt.Sprintf("; do not resend to the whole group, retry only the failed recipients by sending to %q", summary.RetryRecipient)
	} else {
		msg += "; do not resend to the whole group"
	}
	return &groupSendError{msg: msg, partial: true}
}

// groupAttachmentWarnings collects the attachment warnings across a group
// send's recipients. Every recipient is sent the same attachments, so the same
// file usually fails for each of them; it is reported once.
func groupAttachmentWarnings(results []groupRecipientResult) []hubclient.AttachmentWarning {
	var out []hubclient.AttachmentWarning
	seen := make(map[hubclient.AttachmentWarning]bool)
	for _, r := range results {
		for _, w := range r.AttachmentWarnings {
			if !seen[w] {
				seen[w] = true
				out = append(out, w)
			}
		}
	}
	return out
}

// groupSendCounts formats a group send's outcome counts.
func groupSendCounts(s groupSendResult) string {
	counts := fmt.Sprintf("%d accepted, %d deferred, %d failed", s.Delivered, s.Deferred, s.Failed)
	if s.Unknown > 0 {
		counts += fmt.Sprintf(", %d unknown", s.Unknown)
	}
	return counts + fmt.Sprintf(" (of %d total)", s.Total)
}

// printGroupSendSummary prints the human summary of a group send: the counts,
// then every recipient grouped by outcome, in the order given on the command
// line, so the delivered set is clear even when progress lines interleave.
func printGroupSendSummary(s groupSendResult, interrupted bool) {
	if interrupted {
		fmt.Println("Interrupted: in-flight sends were cancelled.")
	}
	succeeded := s.Delivered + s.Deferred
	if succeeded == s.Total {
		if s.Deferred > 0 {
			fmt.Printf("Group send complete: %d/%d accepted, %d deferred.\n", s.Delivered, s.Total, s.Deferred)
		} else {
			fmt.Printf("Group send complete: %d/%d accepted.\n", s.Delivered, s.Total)
		}
		return
	}
	fmt.Printf("Group send incomplete: %s.\n", groupSendCounts(s))
	var delivered, deferred []string
	for _, r := range s.Results {
		switch r.Status {
		case groupStatusDelivered:
			delivered = append(delivered, r.Recipient)
		case groupStatusDeferred:
			deferred = append(deferred, r.Recipient)
		}
	}
	if len(delivered) > 0 {
		fmt.Printf("Accepted (%d): %s\n", len(delivered), strings.Join(delivered, ", "))
	}
	if len(deferred) > 0 {
		fmt.Printf("Deferred (%d): %s\n", len(deferred), strings.Join(deferred, ", "))
	}
	for _, status := range []string{groupStatusFailed, groupStatusUnknown} {
		label := "Failed"
		count := s.Failed
		if status == groupStatusUnknown {
			label = "Unknown (may have been delivered)"
			count = s.Unknown
		}
		if count == 0 {
			continue
		}
		fmt.Printf("%s (%d):\n", label, count)
		for _, r := range s.Results {
			if r.Status == status {
				fmt.Printf("  %s: %s\n", r.Recipient, r.Error)
			}
		}
	}
	if s.RetryRecipient != "" {
		// RetryRecipient is a valid recipient argument for any number of
		// failures (bare for one, group[...] for several).
		fmt.Printf("To retry only the failed recipients, send to %q.\n", s.RetryRecipient)
	}
}

var messageChannelsCmd = &cobra.Command{
	Use:   "channels",
	Short: "List available message channels",
	Long:  "Lists the registered message broker channels that can be targeted with --channel.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		hubCtx, err := requireHub(projectPath)
		if err != nil {
			return err
		}
		if !isJSONOutput() {
			PrintUsingHub(hubCtx.Endpoint)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		channels, err := hubCtx.Client.Messages().ListChannels(ctx)
		if err != nil {
			return wrapHubError(err)
		}

		if isJSONOutput() {
			return outputJSON(channels)
		}

		if len(channels) == 0 {
			fmt.Println("No message channels registered.")
			return nil
		}

		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "NAME\tSTATUS\tTYPE")
		for _, ch := range channels {
			chType := "broker"
			if ch.Observer {
				chType = "observer"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", ch.Name, ch.Status, chType)
		}
		return tw.Flush()
	},
}

// extractMentions delegates to the shared messages.ExtractProseMentions, so
// an @-mention inside a fenced code block, an inline backtick span, or a
// quoted '>' line is not treated as an address. Agent bodies pasting logs or
// diffs are common enough that this matters for the CLI's own
// explicit-mentions list, same as it does for the server's body parsing.
func extractMentions(text string) []string {
	return messages.ExtractProseMentions(text)
}

// maxMentionRecipients is an alias for the shared constant.
const maxMentionRecipients = messages.MaxMentionRecipients

// filterMentionNames drops any name equal (case-insensitively) to selfSlug or
// primarySlug. This matters against an old hub, which does not exclude the
// sender from an explicit mentions list the way the new hub's
// fanOutAgentMentions does.
func filterMentionNames(names []string, selfSlug, primarySlug string) []string {
	if len(names) == 0 {
		return nil
	}
	var out []string
	for _, name := range names {
		if selfSlug != "" && strings.EqualFold(name, selfSlug) {
			continue
		}
		if primarySlug != "" && strings.EqualFold(name, primarySlug) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// printNoAgentWoken prints one line to stderr when the hub reports that a
// group post reached no agent.
func printNoAgentWoken(result *hubclient.OutboundMessageResult) {
	if isJSONOutput() || result == nil || !result.NoAgentWoken {
		return
	}
	if d := result.DefaultAgentResult; d != nil {
		reason := defaultAgentNotWokenReason(d)
		if d.Slug == "" {
			fmt.Fprintf(os.Stderr, "No agent was woken: the default agent could not be reached (%s).\n", reason)
		} else {
			fmt.Fprintf(os.Stderr, "No agent was woken: default agent @%s was not reached (%s).\n", d.Slug, reason)
		}
		return
	}
	fmt.Fprintln(os.Stderr, "No agent was woken by this post.")
}

func defaultAgentNotWokenReason(d *messages.MentionResult) string {
	var stateDesc string
	if d.AgentPhase != "" {
		stateDesc = "state: " + suspendedPhaseLabel(d.AgentPhase, d.SuspendReason)
	}

	switch {
	case stateDesc != "" && d.Error != "":
		if d.Status != "" && d.Status != "error" {
			return fmt.Sprintf("%s; %s: %s", stateDesc, d.Status, d.Error)
		}
		return fmt.Sprintf("%s; %s", stateDesc, d.Error)
	case stateDesc != "":
		if d.Status != "" && d.Status != "error" {
			return fmt.Sprintf("%s; %s", d.Status, stateDesc)
		}
		return stateDesc
	case d.Error != "":
		if d.Status != "" {
			return fmt.Sprintf("%s: %s", d.Status, d.Error)
		}
		return d.Error
	default:
		return d.Status
	}
}

// warnInvalidBodyConvRefs emits a stderr warning at send time when the message
// body contains a truncated or malformed conv:<id> reference (for example
// conv:69e36cbf or conv:69e36cbf... in a brief), so the sender sees the mistake
// before the recipient fails to resolve it (ptone/scion#8469).
func warnInvalidBodyConvRefs(text string) {
	if isJSONOutput() {
		return
	}
	for _, bad := range findInvalidBodyConvRefs(text) {
		fmt.Fprintf(os.Stderr, "Warning: message body contains truncated or invalid conversation reference %q; use a full 36-character UUID (conv:<uuid>) so recipients can resolve it.\n", bad)
	}
}

func findInvalidBodyConvRefs(text string) []string {
	const prefix = "conv:"
	var out []string
	seen := make(map[string]bool)
	offset := 0
	for offset < len(text) {
		rel := strings.Index(text[offset:], prefix)
		if rel < 0 {
			break
		}
		idx := offset + rel
		if idx > 0 {
			prev := text[idx-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') ||
				(prev >= '0' && prev <= '9') || prev == '/' || prev == ':' ||
				prev == '_' || prev == '-' || prev == '.' {
				offset = idx + len(prefix)
				continue
			}
		}
		after := text[idx+len(prefix):]
		end := 0
		hexCount := 0
		for end < len(after) {
			c := after[end]
			if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
				hexCount++
				end++
				continue
			}
			if c == '-' {
				end++
				continue
			}
			break
		}
		offset = idx + len(prefix) + end
		if end == 0 || hexCount < 4 {
			continue
		}
		// Ignore hex prefixes of non-hex words such as "conv:default".
		if end < len(after) {
			next := after[end]
			if (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') ||
				(next >= '0' && next <= '9') || next == '_' {
				continue
			}
		}
		tok := after[:end]
		if len(tok) == 36 {
			if _, err := uuid.Parse(tok); err == nil {
				continue
			}
		}
		candidate := prefix + tok
		if !seen[candidate] {
			seen[candidate] = true
			out = append(out, candidate)
		}
	}
	return out
}

// printMentionResults prints one line per mention result to stderr,
// describing the outcome for names that were not cleanly delivered. Skipped
// entirely under --json output, where the caller includes the results in the
// JSON response instead. Callers must call it before printing the send
// confirmation, so the confirmation stays the last line of output.
func printMentionResults(results []messages.MentionResult) {
	if isJSONOutput() {
		return
	}
	for _, r := range results {
		switch r.Status {
		case "delivered":
			// AgentPhase covers every non-running phase alike (stopped,
			// suspended, errored, still starting, ...) — the hub delivers
			// a mention regardless of which one it is, so the wording here
			// must not claim it "resumes", which is only accurate for
			// stopped/suspended.
			if r.AgentPhase != "" && r.AgentPhase != "running" {
				fmt.Fprintf(os.Stderr, "@%s is %s; it will see this mention once it is running.\n", r.Slug, r.AgentPhase)
			} else {
				fmt.Fprintf(os.Stderr, "Mention notification sent to @%s.\n", r.Slug)
			}
		case "held":
			fmt.Fprintf(os.Stderr, "@%s is suspended; mention is queued and will be delivered on resume.\n", r.Slug)
		case "not_found":
			fmt.Fprintf(os.Stderr, "Note: @%s is not an agent in this project; no agent was notified.\n", r.Slug)
		case "unauthorized":
			fmt.Fprintf(os.Stderr, "Warning: mention to @%s was denied (message delivery not authorized)\n", r.Slug)
		case "suppressed":
			fmt.Fprintf(os.Stderr, "Warning: mention to @%s was suppressed by loop protection; retry later\n", r.Slug)
		case "rate_limited":
			fmt.Fprintf(os.Stderr, "Warning: mention to @%s was rate-limited; retry later\n", r.Slug)
		case "ambiguous":
			fmt.Fprintf(os.Stderr, "Warning: mention to @%s delivery is ambiguous; it may or may not have been delivered\n", r.Slug)
		case "timeout":
			fmt.Fprintf(os.Stderr, "Warning: mention to @%s timed out and was not attempted\n", r.Slug)
		default:
			if r.Error != "" {
				fmt.Fprintf(os.Stderr, "Warning: mention to @%s failed: %s\n", r.Slug, r.Error)
			} else {
				fmt.Fprintf(os.Stderr, "Warning: mention to @%s: %s\n", r.Slug, r.Status)
			}
		}
	}
}

// printAttachmentWarnings prints one stderr line per attachment the hub
// could not record or bind on a sent message (ptone/scion#3667,
// ptone/scion#6766). The message itself was sent, so this is a warning and the
// exit status is unchanged. Skipped under --json output, where the warnings
// are part of the JSON response.
func printAttachmentWarnings(warnings []hubclient.AttachmentWarning) {
	if isJSONOutput() {
		return
	}
	for _, w := range warnings {
		name := w.Path
		if name == "" {
			name = w.ID
		}
		fmt.Fprintf(os.Stderr, "Warning: attachment %s was not delivered: %s\n", name, w.Reason)
	}
}

// sendMentionMessages resolves @mentions and --cc names against project agents
// and sends TypeMention messages to each resolved agent. The primary recipient
// is excluded from mentions. Unresolved names produce a non-fatal stderr note
// and do not fail the primary send.
func sendMentionMessages(hubCtx *HubContext, sender, primaryRecipient, messageText string, mentionNames []string, groupUserHandles map[string]bool, agentSvc hubclient.AgentService) {
	if len(mentionNames) == 0 {
		return
	}

	// List project agents for resolution
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := agentSvc.List(ctx, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not list project agents for @mention resolution: %s\n", err)
		return
	}
	if resp == nil {
		return
	}

	// Build lookup map of known agents (slug -> slug with original case).
	// Keyed by Slug, not Name: a mention names the agent's slug (e.g.
	// "@my-agent"), which can differ from its display Name, so looking up
	// by Name missed or mis-resolved any agent whose Name and Slug diverge.
	knownAgents := make(map[string]string, len(resp.Agents))
	for _, a := range resp.Agents {
		knownAgents[strings.ToLower(a.Slug)] = a.Slug
	}

	// Determine the primary recipient's slug for dedup
	primarySlug := strings.ToLower(strings.TrimPrefix(primaryRecipient, "agent:"))

	// Resolve mentions and deduplicate
	var resolved []string
	seen := make(map[string]bool)
	seen[primarySlug] = true // skip primary recipient

	for _, name := range mentionNames {
		if len(resolved) >= maxMentionRecipients {
			fmt.Fprintf(os.Stderr, "Warning: too many @mentions; only the first %d will receive mention notifications\n", maxMentionRecipients)
			break
		}
		lower := strings.ToLower(name)
		if seen[lower] {
			continue
		}
		seen[lower] = true

		slug, ok := knownAgents[lower]
		if !ok {
			// A raw-email @mention or a RecipientUser handle from group[...]
			// addresses a human rather than an agent (mirroring hub
			// dropHumanMentionResults), so omit the note.
			if strings.Contains(name, "@") || groupUserHandles[lower] {
				continue
			}
			fmt.Fprintf(os.Stderr, "Note: @%s is not an agent in this project; no agent was notified.\n", name)
			continue
		}
		resolved = append(resolved, slug)
	}

	if len(resolved) == 0 {
		return
	}

	// Send TypeMention to each resolved agent
	var wg sync.WaitGroup
	for _, slug := range resolved {
		wg.Add(1)
		go func(agentSlug string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			mentionMsg := messages.NewMention(sender, "agent:"+agentSlug, messageText, primaryRecipient)
			if _, err := agentSvc.SendStructuredMessageWithOptions(ctx, agentSlug, mentionMsg, hubclient.SendMessageOptions{
				ClientTimezone: cliClientTimezone(),
			}); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to send mention to @%s: %s\n", agentSlug, err)
				return
			}
			if !isJSONOutput() {
				fmt.Fprintf(os.Stderr, "Mention notification sent to @%s.\n", agentSlug)
			}
		}(slug)
	}
	wg.Wait()
}

// resolveMessageBody determines the message body from flags or positional args.
// Priority: --body-file > positional args. A positional body of exactly "-",
// a single-line positional body of one or more @mentions followed by a lone "-",
// or --body-file -, reads the body from stdin. When mentions precede "-", the
// mentions are prepended to the stdin body on a leading line; if stdin is empty
// after trimming trailing CR/LF characters, "" is returned (matching stdin-only
// "-") so RunE rejects an empty body rather than sending bare mentions.
//
// Newline rule (the same for every non-positional source): trailing CR/LF
// characters are trimmed, so the newline that echo, a heredoc, or an editor
// adds at end-of-file is not sent. Interior newlines and leading
// or trailing spaces are preserved exactly. Positional bodies are used as
// given.
func resolveMessageBody(bodyFile string, positionalBody string) (string, error) {
	if bodyFile != "" {
		if positionalBody != "" {
			return "", fmt.Errorf("--body-file and positional message arguments are mutually exclusive")
		}
		if bodyFile == "-" {
			return readMessageBody(os.Stdin, "stdin")
		}
		file, err := os.Open(bodyFile)
		if err != nil {
			return "", fmt.Errorf("failed to open body file: %w", err)
		}
		defer func() { _ = file.Close() }()
		return readMessageBody(file, "body file")
	}
	if positionalBody == "-" {
		return readMessageBody(os.Stdin, "stdin")
	}
	if prefix, ok := splitMentionsStdinPrefix(positionalBody); ok {
		body, err := readMessageBody(os.Stdin, "stdin")
		if err != nil {
			return "", err
		}
		if body == "" {
			return "", nil
		}
		combined := prefix + "\n" + body
		if len(combined) > messages.MaxMsgSize {
			return "", fmt.Errorf("message body from stdin exceeds maximum size of %d bytes", messages.MaxMsgSize)
		}
		return combined, nil
	}
	return positionalBody, nil
}

// splitMentionsStdinPrefix reports whether positionalBody is a single-line
// sequence of one or more @mention tokens followed by a standalone "-" token.
// When true, it returns the space-joined mention tokens without the trailing "-".
func splitMentionsStdinPrefix(positionalBody string) (string, bool) {
	if strings.ContainsAny(positionalBody, "\r\n") {
		return "", false
	}
	fields := strings.Fields(positionalBody)
	if len(fields) < 2 || fields[len(fields)-1] != "-" {
		return "", false
	}
	mentions := fields[:len(fields)-1]
	for _, tok := range mentions {
		if len(messages.ExtractMentions(tok)) != 1 {
			return "", false
		}
	}
	return strings.Join(mentions, " "), true
}

// readMessageBody reads up to messages.MaxMsgSize+1 bytes from r and rejects
// anything over messages.MaxMsgSize before trimming, so a body that is cut
// off at the read limit is never sent in truncated form (trimming first
// could pull an over-limit read back under the limit). It then trims
// trailing CR/LF characters. source names r in error messages.
func readMessageBody(r io.Reader, source string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(messages.MaxMsgSize)+1))
	if err != nil {
		return "", fmt.Errorf("failed to read message from %s: %w", source, err)
	}
	if len(data) > messages.MaxMsgSize {
		return "", fmt.Errorf("message body from %s exceeds maximum size of %d bytes", source, messages.MaxMsgSize)
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func init() {
	// Retained flags (core message functionality)
	messageCmd.Flags().BoolVarP(&msgInterrupt, "interrupt", "i", false, "Interrupt the harness before sending the message")
	messageCmd.Flags().BoolVarP(&msgWake, "wake", "w", false, "Resume a suspended agent before delivering the message")
	messageCmd.Flags().StringVar(&msgReplyTo, "reply-to", "", "Stored message ID (UUID) this message replies to: the incoming envelope's message_id in the same conversation, or on Live targets an authorized message from another native chat conversation (not a conversation or thread ID)")
	messageCmd.Flags().StringVar(&msgWait, "wait", "", "Wait for delivery to settle after sending (optional duration with '=', e.g. --wait or --wait=2m; default 120s, max 10m; requires hub.message_delivery_status)")
	messageCmd.Flags().Lookup("wait").NoOptDefVal = messageWaitDefaultSentinel
	messageCmd.Flags().StringArrayVar(&msgArtifacts, "artifact", nil, "Reference a published artifact (work product to review, version or find later; use --attach for a file that is part of this message) (scion://artifact/<id>[@<seq>]), repeatable, at most 10. The reference is added to the message text and the recipient is shown how to fetch it; the hub attaches only artifacts you can read.")
	messageCmd.Flags().StringArrayVar(&msgAttach, "attach", nil, fmt.Sprintf("Attach a file as part of this message, repeatable, at most %d (use --artifact for work product to review, version or find later). Files exceeding the hub's per-file size limit for the active attachment path are refused before uploading or staging. When the hub stores attachments as artifacts, the file is uploaded and an agent recipient gets it in ~/.scion/inbox/<message-id>/. Otherwise use paths under /workspace or /scion-volumes (bare relative paths resolve to /workspace); attachments the hub cannot read are reported as warnings after an agent's send.", messages.MaxAttachments))
	messageCmd.Flags().StringVarP(&msgBody, "message", "m", "", "Message body (alternative to positional args or --body-file)")
	messageCmd.Flags().StringVar(&msgBodyFile, "body-file", "", "Read message body from a file instead of positional args ('-' reads stdin; trailing CR/LF characters are trimmed)")
	messageCmd.Flags().StringVar(&msgDecisions, "decisions", "", "Send a decision prompt: a JSON array of {id?, question, choices, default?, allow_other?} objects for a user or conversation to answer (agents only; needs the web.decisions experiment; see Decision prompts above for schema and limits). The body becomes the optional intro")
	messageCmd.Flags().StringVar(&msgDecisionsFile, "decisions-file", "", "Read the --decisions JSON from a file ('-' reads stdin, which then excludes --body-file -)")
	messageCmd.Flags().StringArrayVar(&msgSecretRequests, "secret-request", nil, "Request an agent-scoped secret key from a user or conversation (repeatable; defaults to type on_demand; agents only; needs the hub.agent_secrets experiment). The body becomes the optional intro")
	messageCmd.Flags().StringVar(&msgSecretDescription, "secret-description", "", "With a single --secret-request: description explaining what the secret is for")
	messageCmd.Flags().StringVar(&msgSecretRequestFile, "secret-request-file", "", "Read secret request entries (JSON array of {key, description, type, target}; type defaults to on_demand — use environment only when a tool must find it in env at next restart, or file with target) from a file ('-' reads stdin, which then excludes --body-file -)")
	messageCmd.Flags().StringVar(&msgCommandRequestKey, "command-request", "", "Propose a command to run in the approver's execution container (user DM or group conversation/thread with --approver; agents only; needs the hub.command_requests experiment)")
	messageCmd.Flags().StringVar(&msgCommandInline, "command", "", "With --command-request: inline shell command/script to propose")
	messageCmd.Flags().StringVar(&msgCommandFile, "command-file", "", "With --command-request: read the proposed shell script from a file ('-' reads stdin, which then excludes --body-file -)")
	messageCmd.Flags().StringVar(&msgCommandDescription, "description", "", "With --command-request: plain-text description of what the command does")
	messageCmd.Flags().StringVar(&msgCommandWorkdir, "workdir", "", "With --command-request: absolute working directory inside the execution container (defaults to $HOME)")
	messageCmd.Flags().StringVar(&msgCommandTimeout, "timeout", "", "With --command-request: execution timeout duration (e.g. 15m, 90s; default 10m, max 60m)")
	messageCmd.Flags().BoolVar(&msgCommandShareOutput, "share-output", false, "With --command-request: ask the approver to share a redacted <= 4 KiB output tail back on completion")
	messageCmd.Flags().StringVar(&msgCommandApprover, "approver", "", "With --command-request: named human approver (e.g. @alice@example.com); required when targeting a group conversation or thread (defaults to the human participant in a 1:1 DM)")
	messageCmd.Flags().BoolVar(&msgDecisionsUpdate, "update", false, "With --decisions/--decisions-file or --secret-request/--secret-request-file: replace items whose keys already exist (a new version each); without it, reusing an id or pending key is refused. To revise an unanswered set on one card, resend all still-pending keys of that set. To retire without a replacement, use 'scion decisions withdraw' or 'scion secret request withdraw'")
	messageCmd.Flags().StringVar(&msgProactiveKind, "proactive-kind", "", "With voice-delegate:<user-id>: proactive update category (blocker, completion, or decision)")
	messageCmd.Flags().StringVar(&msgProactiveTopic, "proactive-topic", "", "With voice-delegate:<user-id>: optional topic key for monotonic revisions")
	messageCmd.Flags().StringVar(&msgProactiveState, "proactive-state", "open", "With voice-delegate:<user-id>: topic lifecycle state (open, resolved, or superseded)")
	messageCmd.Flags().Int64Var(&msgProactivePrevRev, "proactive-prev-revision", 0, "With voice-delegate:<user-id>: expected previous topic revision when updating an existing topic")
	messageCmd.Flags().StringVar(&msgProactiveSummary, "proactive-summary", "", "With voice-delegate:<user-id>: concise <=180-char summary (defaults to message body)")
	messageCmd.Flags().StringVar(&msgProactiveDecisionID, "proactive-decision-id", "", "With voice-delegate:<user-id> --proactive-kind decision: UUID of the pending decision")
	messageCmd.Flags().StringVar(&msgProactiveIdempotencyKey, "proactive-idempotency-key", "", "With voice-delegate:<user-id>: optional caller idempotency key")

	// Removed flags — kept (hidden) only so their use gets actionable
	// guidance instead of an unknown-flag error. See Args and RunE.
	messageCmd.Flags().String("to", "", "Not a flag: pass the recipient as the first positional argument")
	messageCmd.Flags().BoolP("broadcast", "b", false, "Removed: address recipients explicitly or use a group conversation instead")
	messageCmd.Flags().BoolP("all", "a", false, "Removed: address recipients explicitly or use a group conversation instead")
	messageCmd.Flags().String("in", "", "Removed: use 'scion schedule create --in' instead")
	messageCmd.Flags().String("at", "", "Removed: use 'scion schedule create --at' instead")
	messageCmd.Flags().Bool("plain", false, "Removed: plain-text delivery is no longer supported on 'scion message'")
	messageCmd.Flags().Bool("raw", false, "Removed: use 'scion keys' instead")
	messageCmd.Flags().Bool("notify", false, "Removed: use 'scion notifications subscribe' instead")
	messageCmd.Flags().String("channel", "", "Removed: address conversations with conv:<uuid> or @<agent-name> instead")
	messageCmd.Flags().String("thread-id", "", "Removed: address conversations with conv:<uuid> instead")
	messageCmd.Flags().StringArray("cc", nil, "Removed: use group[...] addressing or body @mentions instead")

	// Hide removed and hint-only flags from help
	_ = messageCmd.Flags().MarkHidden("to")
	_ = messageCmd.Flags().MarkHidden("broadcast")
	_ = messageCmd.Flags().MarkHidden("all")
	_ = messageCmd.Flags().MarkHidden("in")
	_ = messageCmd.Flags().MarkHidden("at")
	_ = messageCmd.Flags().MarkHidden("plain")
	_ = messageCmd.Flags().MarkHidden("raw")
	_ = messageCmd.Flags().MarkHidden("notify")
	_ = messageCmd.Flags().MarkHidden("channel")
	_ = messageCmd.Flags().MarkHidden("thread-id")
	_ = messageCmd.Flags().MarkHidden("cc")

	messageCmd.AddCommand(messageChannelsCmd)
	rootCmd.AddCommand(messageCmd)
}

// attachmentRoots are the roots staged --attach paths must lie under; the
// first is the base of a bare relative path. Tests point them at a temporary
// directory.
var attachmentRoots = []string{"/workspace", "/scion-volumes"}

// isRelativeAttachmentPath reports whether p is a bare relative path that
// should be joined against attachmentRoots[0]. On Windows, root-relative paths
// starting with '/' or '\' (e.g. "/pkg/api/types.go", `\workspace\report.txt`)
// and drive-relative paths with a volume prefix (e.g. "C:report.txt") return
// false from filepath.IsAbs; treating them as non-relative prevents them from
// being silently re-rooted under attachmentRoots[0].
func isRelativeAttachmentPath(p string) bool {
	if p == "" || filepath.IsAbs(p) || os.IsPathSeparator(p[0]) || filepath.VolumeName(p) != "" {
		return false
	}
	return true
}

// isDOSDriveVolume reports whether vol is a two-byte Windows drive volume
// prefix such as "C:" (as opposed to a UNC share like `\\server\share` or a
// device namespace prefix).
func isDOSDriveVolume(vol string) bool {
	return len(vol) == 2 && vol[1] == ':' &&
		((vol[0] >= 'a' && vol[0] <= 'z') || (vol[0] >= 'A' && vol[0] <= 'Z'))
}

// attachmentCheckRoot qualifies a drive-less rooted attachment root (such as
// the default "/workspace" or "/scion-volumes" on Windows) with resolved's DOS
// drive volume when resolved carries one. This avoids resolving a drive-less
// root against a different process-CWD drive, while leaving drive-qualified
// roots, relative roots, and non-drive volumes (e.g. UNC shares) unchanged.
func attachmentCheckRoot(root, resolved string) string {
	if filepath.VolumeName(root) == "" && len(root) > 0 && os.IsPathSeparator(root[0]) {
		if vol := filepath.VolumeName(resolved); isDOSDriveVolume(vol) {
			return vol + root
		}
	}
	return root
}

// resolveAttachmentPath resolves a relative or absolute attachment path.
// Relative paths are resolved relative to the first of the attachment roots
// (attachmentRoots). Absolute paths outside the attachment roots are filtered
// out with a warning. Returns "" for filtered paths.
func resolveAttachmentPath(p string) string {
	if err := pathcanon.ValidInputPath(p); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: attachment path %q is outside allowed roots "+
			"(/workspace, /scion-volumes); skipping\n", p)
		return ""
	}

	if isRelativeAttachmentPath(p) {
		p = filepath.Join(attachmentRoots[0], p)
	}

	// Resolve symlinks to prevent directory traversal via symlinks
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		// If we can't resolve (e.g., file doesn't exist yet), fall back to Clean
		resolved = filepath.Clean(p)
	}

	for _, root := range attachmentRoots {
		checkRoot := attachmentCheckRoot(root, resolved)
		if ok, err := pathcanon.Within(checkRoot, resolved); err == nil && ok {
			return resolved
		}
	}

	fmt.Fprintf(os.Stderr, "Warning: attachment path %q is outside allowed roots "+
		"(/workspace, /scion-volumes); skipping\n", p)
	return ""
}

// copyFile copies the file at src to dst, preserving permissions.
func copyFile(src, dst string) (err error) {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = srcFile.Close() }()

	srcInfo, err := srcFile.Stat()
	if err != nil {
		return err
	}

	dstFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, srcInfo.Mode())
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := dstFile.Close(); err == nil {
			err = closeErr
		}
	}()

	_, err = io.Copy(dstFile, srcFile)
	return err
}

// uniqueDest returns a unique destination path in dir for basename. If basename
// already exists in dir, appends _1, _2, etc. before the extension.
func uniqueDest(dir, basename string) (string, error) {
	dest := filepath.Join(dir, basename)
	_, err := os.Stat(dest)
	if err != nil {
		if os.IsNotExist(err) {
			return dest, nil
		}
		return "", err
	}

	ext := filepath.Ext(basename)
	name := strings.TrimSuffix(basename, ext)
	for i := 1; ; i++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s_%d%s", name, i, ext))
		_, err := os.Stat(candidate)
		if err != nil {
			if os.IsNotExist(err) {
				return candidate, nil
			}
			return "", err
		}
	}
}

// scratchpadTargets returns the container paths the scratchpad shared dir
// may be mounted at, in probe order. The layout authority computes them
// (projectfs.SharedDirTargets); a variable so tests can point it at a
// temporary directory.
var scratchpadTargets = func() []string {
	return projectfs.SharedDirTargets(projectfs.ScratchpadName, "")
}

// findScratchpad returns the first scratchpad target that is a directory in
// this container, or "" when none is.
func findScratchpad() string {
	for _, target := range scratchpadTargets() {
		if info, err := os.Stat(target); err == nil && info.IsDir() {
			return target
		}
	}
	return ""
}

// stageAttachments copies attachment files to the scratchpad shared volume
// and returns the new paths. Returns an error if the scratchpad is not
// available — attachments require shared storage for cross-agent delivery.
func stageAttachments(paths []string) (staged []string, err error) {
	return stageAttachmentsWithLimit(paths, 0)
}

// stageAttachmentsWithLimit copies attachment files to the scratchpad shared
// volume and returns the new paths. When maxBytes > 0, any file whose target
// size exceeds maxBytes is rejected before any file is copied, and the
// staging directory is cleaned up.
func stageAttachmentsWithLimit(paths []string, maxBytes int64) (staged []string, err error) {
	scratchpad := findScratchpad()

	// Check scratchpad availability — hard error if absent
	if scratchpad == "" {
		return nil, fmt.Errorf("scratchpad volume not available at %s; "+
			"attachments require a scratchpad shared volume for cross-agent "+
			"file transfer. Create one with: scion shared-dir create scratchpad",
			strings.Join(scratchpadTargets(), " or "))
	}

	// Determine agent slug for per-agent directory
	agentSlug := os.Getenv("SCION_AGENT_NAME")
	if agentSlug == "" {
		agentSlug = projectfs.AttachmentChannelUser
	}

	// Generate per-message staging directory under agent slug
	msgID := api.NewUUID()
	relDir, err := projectfs.AttachmentRelDir(agentSlug, msgID)
	if err != nil {
		return nil, fmt.Errorf("attachment staging directory: %w", err)
	}
	stageDir := filepath.Join(scratchpad, filepath.FromSlash(relDir))
	if err := os.MkdirAll(stageDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create attachment staging directory: %w", err)
	}

	// Clean up staging directory if we return an error
	defer func() {
		if err != nil {
			_ = os.RemoveAll(stageDir)
		}
	}()

	type resolvedAttachment struct {
		orig     string
		resolved string
	}
	validated := make([]resolvedAttachment, 0, len(paths))
	for _, p := range paths {
		// Resolve path
		resolved := resolveAttachmentPath(p)
		if resolved == "" {
			continue // filtered out (warning already printed)
		}

		// Validate file exists, is a regular file, and fits the hub's advertised limit.
		// resolveAttachmentPath already resolved symlinks via filepath.EvalSymlinks,
		// so resolved points to the target file whose size is checked here.
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("attachment %q: %w", p, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("attachment %q: not a regular file", p)
		}
		if err := checkAttachmentSize(p, info.Size(), maxBytes); err != nil {
			return nil, err
		}
		validated = append(validated, resolvedAttachment{orig: p, resolved: resolved})
	}

	staged = make([]string, 0, len(validated))
	for _, item := range validated {
		// Copy to staging directory (handle duplicate basenames)
		dest, err := uniqueDest(stageDir, filepath.Base(item.resolved))
		if err != nil {
			return nil, fmt.Errorf("failed to determine destination for attachment %q: %w", item.orig, err)
		}
		if err := copyFile(item.resolved, dest); err != nil {
			return nil, fmt.Errorf("failed to stage attachment %q: %w", item.orig, err)
		}
		staged = append(staged, dest)
	}

	return staged, nil
}
