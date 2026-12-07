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
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
)

const (
	messageWaitDefaultDuration  = 120 * time.Second
	messageWaitDefaultFlagValue = "120s"
	// messageWaitDefaultSentinel is set as NoOptDefVal on --wait so bare
	// --wait can be distinguished from an explicit --wait=120s when checking
	// for a mistakenly space-separated duration argument (e.g. --wait 2m).
	// Must be printable: pflag uses NUL ("\x00") as its internal usage column
	// separator, so a NUL sentinel corrupts --help output.
	messageWaitDefaultSentinel     = "default"
	messageWaitMaxDuration         = 10 * time.Minute
	messageWaitInitialInterval     = 1 * time.Second
	messageWaitMaxInterval         = 5 * time.Second
	messageWaitFinalPollTimeout    = 1 * time.Second
	messageWaitRetryNoticeInterval = 30 * time.Second

	exitCodeDeliveryDelivered    = 0
	exitCodeDeliveryError        = 1
	exitCodeDeliveryFailed       = 2
	exitCodeDeliveryUnconfirmed  = 3
	exitCodeDeliveryTimeout      = 4
	exitCodeDeliveryNotDelivered = 5
)

var (
	messageStatusWait string

	// Injectable clock and sleep for deterministic unit tests.
	messageWaitClock = time.Now
	messageWaitSleep = messageWaitSleepWithContext
)

func messageWaitSleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// deliveryWaitExitError carries the non-zero exit code for --wait outcomes
// (2=failed, 3=unconfirmed, 4=timed out while still accepted, 5=settled
// without live delivery: deferred or not_applicable). When reported is true
// (JSON mode), Unwrap exposes jsonReportedError so Execute suppresses the
// duplicate stderr banner while preserving the exit code.
type deliveryWaitExitError struct {
	code     int
	msg      string
	reported bool
}

func (e *deliveryWaitExitError) Error() string { return e.msg }
func (e *deliveryWaitExitError) ExitCode() int { return e.code }
func (e *deliveryWaitExitError) Unwrap() error {
	if e.reported {
		return &jsonReportedError{msg: e.msg}
	}
	return nil
}

var messageStatusCmd = &cobra.Command{
	Use:   "status <message-id>",
	Short: "Show delivery status for a message by ID",
	Long: `Query the Hub for the body-free delivery status projection of a message by
bare message ID (requires the hub.message_delivery_status experiment).

With --wait[=DUR], polls until the delivery status leaves "accepted" (starting
at 1s and backing off to 5s; default 120s, max 10m).

Exit codes (with --wait):
  0  Delivered
  1  Error (network, auth, invalid flag, or experiment disabled)
  2  Failed
  3  Unconfirmed (partial)
  4  Timed out while still accepted
  5  Settled without live delivery (deferred to catch-up, or not_applicable)`,
	Args: func(cmd *cobra.Command, args []string) error {
		if err := checkSpaceSeparatedWaitArg(cmd, args, false); err != nil {
			return err
		}
		if len(args) != 1 {
			if cmd != nil && cmd.Flags().Changed("wait") {
				if waitVal, err := cmd.Flags().GetString("wait"); err == nil && waitVal == messageWaitDefaultSentinel && len(args) > 1 {
					return newUsageError("accepts 1 arg(s), received %d (for a custom wait duration, use --wait=<duration>, e.g. --wait=2m)", len(args))
				}
			}
			return cobra.ExactArgs(1)(cmd, args)
		}
		return nil
	},
	RunE: runMessageStatus,
}

func init() {
	messageStatusCmd.Flags().StringVar(&messageStatusWait, "wait", "", "Wait for delivery to settle (optional duration with '=', e.g. --wait or --wait=2m; default 120s, max 10m)")
	messageStatusCmd.Flags().Lookup("wait").NoOptDefVal = messageWaitDefaultSentinel
	messageCmd.AddCommand(messageStatusCmd)
}

// isWaitDurationToken reports whether arg looks like a Go duration token that
// a caller likely intended as a value for --wait (e.g. "2m", "30s", "1m30s",
// "500ms", "0s"). Requiring a duration unit character excludes unitless zero
// literals ("0", "+0", "-0", "0.0") that time.ParseDuration otherwise accepts,
// so ordinary numeric tokens are not mistaken for durations.
func isWaitDurationToken(arg string) bool {
	if !strings.ContainsAny(arg, "nsumhµμ") {
		return false
	}
	_, err := time.ParseDuration(arg)
	return err == nil
}

// checkSpaceSeparatedWaitArg rejects space-separated `--wait DUR` invocations
// (e.g. `scion message @agent "hi" --wait 2m` or `scion message status <id> --wait 2m`).
// Because --wait sets NoOptDefVal = messageWaitDefaultSentinel so bare --wait
// works, pflag does not consume a space-separated duration and leaves it in
// positional args. Only args before `--` (ArgsLenAtDash) are inspected, so
// `--wait -- 2m` and `--wait=120s 2m` remain unambiguous escape hatches.
// Callers that accept a message body pass includeMessageHint=true so the error
// also explains `--` and quoting; callers like `scion message status` pass false.
func checkSpaceSeparatedWaitArg(cmd *cobra.Command, args []string, includeMessageHint bool) error {
	if cmd == nil || !cmd.Flags().Changed("wait") {
		return nil
	}
	waitVal, err := cmd.Flags().GetString("wait")
	if err != nil || waitVal != messageWaitDefaultSentinel {
		return nil
	}
	limit := len(args)
	if dash := cmd.Flags().ArgsLenAtDash(); dash >= 0 && dash < limit {
		limit = dash
	}
	for _, arg := range args[:limit] {
		if isWaitDurationToken(arg) {
			if includeMessageHint {
				return newUsageError(
					"--wait does not accept a space-separated duration (%q); use --wait=%s or bare --wait (default %s). If %q is the message, pass -- before positional arguments (e.g., -- %s). If it is part of a multi-word message, quote the entire message.",
					arg, arg, messageWaitDefaultFlagValue, arg, arg,
				)
			}
			return newUsageError(
				"--wait does not accept a space-separated duration (%q); use --wait=%s or bare --wait (default %s)",
				arg, arg, messageWaitDefaultFlagValue,
			)
		}
	}
	return nil
}

func parseMessageWaitDuration(cmd *cobra.Command, raw string) (time.Duration, bool, error) {
	if cmd == nil || !cmd.Flags().Changed("wait") {
		return 0, false, nil
	}
	if raw == messageWaitDefaultSentinel {
		return messageWaitDefaultDuration, true, nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return messageWaitDefaultDuration, true, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, false, newUsageError("invalid --wait duration %q: %v", raw, err)
	}
	if d <= 0 {
		return 0, false, newUsageError("--wait duration must be positive (got %s)", d)
	}
	if d > messageWaitMaxDuration {
		return 0, false, newUsageError("--wait duration %s exceeds maximum %s", d, messageWaitMaxDuration)
	}
	return d, true, nil
}

func runMessageStatus(cmd *cobra.Command, args []string) error {

	waitDur, waitEnabled, err := parseMessageWaitDuration(cmd, messageStatusWait)
	if err != nil {
		return err
	}

	_, client, err := requireHubClient()
	if err != nil {
		return err
	}

	if waitEnabled {
		status, timedOut, err := waitForMessageDelivery(cmdContext(cmd), client, args[0], waitDur, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		return outputAndReturnMessageDeliveryWaitTo(cmd.OutOrStdout(), status, timedOut)
	}

	ctx, cancel := context.WithTimeout(cmdContext(cmd), 30*time.Second)
	defer cancel()

	status, err := client.Messages().GetDelivery(ctx, args[0])
	if err != nil {
		return formatMessageStatusError(err)
	}

	if isJSONOutput() {
		return outputJSON(status)
	}

	return writeMessageDeliveryStatusText(cmd, status)
}

// isTerminalDeliveryPollError reports whether err from GET /api/v1/messages/{id}/delivery
// should abort polling immediately rather than retrying until the wait deadline.
// Auth and not-found / client errors (401, 403, 404, other 4xx except 429/408)
// are terminal; 5xx, 429, 408, and network/transport errors are transient.
func isTerminalDeliveryPollError(err error) bool {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusTooManyRequests, http.StatusRequestTimeout:
			return false
		}
		return apiErr.StatusCode >= 400 && apiErr.StatusCode < 500
	}
	return false
}

// sleepAndBackoff sleeps for min(interval, remaining) while respecting ctx,
// then doubles interval capped at messageWaitMaxInterval.
func sleepAndBackoff(ctx context.Context, interval *time.Duration, remaining time.Duration) error {
	sleepFor := *interval
	if sleepFor > remaining {
		sleepFor = remaining
	}
	if err := messageWaitSleep(ctx, sleepFor); err != nil {
		return err
	}
	*interval *= 2
	if *interval > messageWaitMaxInterval {
		*interval = messageWaitMaxInterval
	}
	return nil
}

// waitForMessageDelivery polls GET /api/v1/messages/{id}/delivery starting at
// 1s and backing off exponentially to 5s until deliveryStatus is no longer
// "accepted" or timeout elapses. Transient poll errors (5xx, 429, network)
// are retried with the same backoff until the deadline, writing a rate-limited
// notice to errOut while retrying; 401/403/404 and non-agent recipients stop
// immediately.
func waitForMessageDelivery(ctx context.Context, client hubclient.Client, messageID string, timeout time.Duration, errOut io.Writer) (*hubclient.MessageDeliveryStatus, bool, error) {
	if errOut == nil {
		errOut = os.Stderr
	}
	deadline := messageWaitClock().Add(timeout)
	interval := messageWaitInitialInterval
	var lastStatus *hubclient.MessageDeliveryStatus
	var lastRetryNotice time.Time

	for {
		remaining := deadline.Sub(messageWaitClock())
		reqTimeout := 30 * time.Second
		if remaining <= 0 {
			reqTimeout = messageWaitFinalPollTimeout
		} else if remaining < reqTimeout {
			reqTimeout = remaining
		}
		reqCtx, reqCancel := context.WithTimeout(ctx, reqTimeout)
		st, err := client.Messages().GetDelivery(reqCtx, messageID)
		reqCancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if isTerminalDeliveryPollError(err) {
				return nil, false, formatMessageStatusError(err)
			}
			now := messageWaitClock()
			remaining = deadline.Sub(now)
			if remaining <= 0 {
				if lastStatus != nil {
					return lastStatus, true, nil
				}
				return nil, false, formatMessageStatusError(err)
			}
			if lastRetryNotice.IsZero() || now.Sub(lastRetryNotice) >= messageWaitRetryNoticeInterval {
				_, _ = fmt.Fprintf(errOut, "Hub unreachable, retrying until %s: %v\n", clitime.Format(deadline, clitime.Clock), err)
				lastRetryNotice = now
			}
			if serr := sleepAndBackoff(ctx, &interval, remaining); serr != nil {
				return nil, false, serr
			}
			continue
		}
		lastStatus = st
		if st.DeliveryStatus != store.DeliveryStatusAccepted {
			return st, false, nil
		}
		if st.RecipientKind != "agent" {
			return nil, false, fmt.Errorf("delivery status is tracked only for agent recipients (recipientKind=%q)", st.RecipientKind)
		}

		remaining = deadline.Sub(messageWaitClock())
		if remaining <= 0 {
			return lastStatus, true, nil
		}
		if err := sleepAndBackoff(ctx, &interval, remaining); err != nil {
			return nil, false, err
		}
	}
}

func deliveryWaitResultError(st *hubclient.MessageDeliveryStatus, timedOut bool, reportedInJSON bool) error {
	if timedOut {
		return &deliveryWaitExitError{
			code:     exitCodeDeliveryTimeout,
			msg:      fmt.Sprintf("timed out waiting for message %s delivery (status: %s)", st.ID, st.DeliveryStatus),
			reported: reportedInJSON,
		}
	}
	switch st.DeliveryStatus {
	case store.DeliveryStatusDelivered:
		return nil
	case store.DeliveryStatusFailed:
		msg := fmt.Sprintf("message %s delivery failed", st.ID)
		if st.FailureReason != nil && *st.FailureReason != "" {
			msg += ": " + *st.FailureReason
		}
		return &deliveryWaitExitError{
			code:     exitCodeDeliveryFailed,
			msg:      msg,
			reported: reportedInJSON,
		}
	case store.DeliveryStatusUnconfirmed:
		return &deliveryWaitExitError{
			code:     exitCodeDeliveryUnconfirmed,
			msg:      fmt.Sprintf("message %s delivery unconfirmed", st.ID),
			reported: reportedInJSON,
		}
	case store.DeliveryStatusDeferred:
		return &deliveryWaitExitError{
			code:     exitCodeDeliveryNotDelivered,
			msg:      fmt.Sprintf("message %s was deferred for catch-up (recipient is reincarnating)", st.ID),
			reported: reportedInJSON,
		}
	case store.DeliveryStatusNotApplicable:
		return &deliveryWaitExitError{
			code:     exitCodeDeliveryNotDelivered,
			msg:      fmt.Sprintf("message %s has no live delivery (status: not_applicable)", st.ID),
			reported: reportedInJSON,
		}
	default:
		return &deliveryWaitExitError{
			code:     exitCodeDeliveryError,
			msg:      fmt.Sprintf("message %s ended in unexpected delivery status %q", st.ID, st.DeliveryStatus),
			reported: reportedInJSON,
		}
	}
}

func outputAndReturnMessageDeliveryWaitTo(out io.Writer, st *hubclient.MessageDeliveryStatus, timedOut bool) error {
	if isJSONOutput() {
		if out == nil {
			out = os.Stdout
		}
		if err := writeJSONTo(out, st); err != nil {
			return err
		}
		return deliveryWaitResultError(st, timedOut, true)
	}
	if err := writeMessageDeliveryStatusTextTo(out, st); err != nil {
		return err
	}
	return deliveryWaitResultError(st, timedOut, false)
}

func formatMessageStatusError(err error) error {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w (hint: message delivery status and --wait require the hub.message_delivery_status experiment)", err)
	}
	return err
}

func writeMessageDeliveryStatusText(cmd *cobra.Command, st *hubclient.MessageDeliveryStatus) error {
	return writeMessageDeliveryStatusTextTo(cmd.OutOrStdout(), st)
}

func writeMessageDeliveryStatusTextTo(out io.Writer, st *hubclient.MessageDeliveryStatus) error {
	if out == nil {
		out = os.Stdout
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "ID\t%s\n", st.ID)
	if st.ConversationID != "" {
		_, _ = fmt.Fprintf(tw, "CONVERSATION ID\t%s\n", st.ConversationID)
	}
	if st.RecipientID != "" {
		_, _ = fmt.Fprintf(tw, "RECIPIENT ID\t%s\n", st.RecipientID)
	}
	if st.RecipientKind != "" {
		_, _ = fmt.Fprintf(tw, "RECIPIENT KIND\t%s\n", st.RecipientKind)
	}
	_, _ = fmt.Fprintf(tw, "DELIVERY STATUS\t%s\n", st.DeliveryStatus)
	_, _ = fmt.Fprintf(tw, "DISPATCH STATE\t%s\n", st.DispatchState)
	_, _ = fmt.Fprintf(tw, "VERIFIED\t%s\n", formatVerifiedStatus(st.Verified, st.DeliveryStatus))
	_, _ = fmt.Fprintf(tw, "HELD\t%t\n", st.Held)
	_, _ = fmt.Fprintf(tw, "ACCEPTED AT\t%s\n", clitime.Format(st.AcceptedAt, clitime.Full))
	if st.DispatchedAt != nil {
		_, _ = fmt.Fprintf(tw, "DISPATCHED AT\t%s\n", clitime.Format(*st.DispatchedAt, clitime.Full))
	} else {
		_, _ = fmt.Fprintf(tw, "DISPATCHED AT\t-\n")
	}
	if st.DeliveredAt != nil {
		_, _ = fmt.Fprintf(tw, "DELIVERED AT\t%s\n", clitime.Format(*st.DeliveredAt, clitime.Full))
	} else {
		_, _ = fmt.Fprintf(tw, "DELIVERED AT\t-\n")
	}
	if st.Outcome != nil && st.Outcome.Verify != "" {
		_, _ = fmt.Fprintf(tw, "VERIFY\t%s\n", st.Outcome.Verify)
	}
	if st.Outcome != nil && st.Outcome.Attempts > 0 {
		_, _ = fmt.Fprintf(tw, "ATTEMPTS\t%d\n", st.Outcome.Attempts)
	}
	if st.FailureReason != nil && *st.FailureReason != "" {
		_, _ = fmt.Fprintf(tw, "FAILURE REASON\t%s\n", *st.FailureReason)
	}
	return tw.Flush()
}

func formatVerifiedStatus(verified *bool, deliveryStatus string) string {
	if verified == nil {
		if deliveryStatus == "delivered" {
			return "unverified (legacy)"
		}
		return "-"
	}
	if *verified {
		return "true"
	}
	return "false"
}
