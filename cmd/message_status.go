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
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var messageStatusJSON bool

var messageStatusCmd = &cobra.Command{
	Use:   "status <message-id>",
	Short: "Show delivery status for a message by ID",
	Long: `Query the Hub for the body-free delivery status projection of a message by
bare message ID (requires the hub.message_delivery_status experiment).`,
	Args: cobra.ExactArgs(1),
	RunE: runMessageStatus,
}

func init() {
	messageStatusCmd.Flags().BoolVar(&messageStatusJSON, "json", false, "Output delivery status as JSON")
	messageCmd.AddCommand(messageStatusCmd)
}

func runMessageStatus(cmd *cobra.Command, args []string) error {
	if messageStatusJSON {
		outputFormat = "json"
	}

	_, client, err := requireHubClient()
	if err != nil {
		return err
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

func formatMessageStatusError(err error) error {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w (hint: message delivery status requires the hub.message_delivery_status experiment)", err)
	}
	return err
}

func writeMessageDeliveryStatusText(cmd *cobra.Command, st *hubclient.MessageDeliveryStatus) error {
	out := cmd.OutOrStdout()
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
