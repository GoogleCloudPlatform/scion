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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	triggerWebhookName                     string
	triggerWebhookDescription              string
	triggerWebhookAuth                     string
	triggerWebhookAllowProjectAgents       bool
	triggerWebhookSignatureMode            string
	triggerWebhookTypePath                 string
	triggerWebhookSubjectPath              string
	triggerWebhookDedupPath                string
	triggerWebhookReplayWindow             int
	triggerWebhookRate                     int
	triggerWebhookBurst                    int
	triggerWebhookMaxBody                  string
	triggerWebhookAgent                    string
	triggerWebhookToSelf                   bool
	triggerWebhookBind                     string
	triggerWebhookPersistent               bool
	triggerWebhookMessage                  string
	triggerWebhookInterrupt                bool
	triggerWebhookWake                     bool
	triggerWebhookListStatus               string
	triggerWebhookListBound                string
	triggerWebhookUpdateDescription        string
	triggerWebhookUpdateStatus             string
	triggerWebhookUpdateBind               string
	triggerWebhookUpdateUnbind             bool
	triggerWebhookUpdatePersistent         bool
	triggerWebhookUpdateAgentLife          bool
	triggerWebhookUpdateAuth               string
	triggerWebhookUpdateAllowProjectAgents bool
	triggerWebhookUpdateSignatureMode      string
	triggerWebhookUpdateTypePath           string
	triggerWebhookUpdateSubjectPath        string
	triggerWebhookUpdateDedupPath          string
	triggerWebhookUpdateRate               int
	triggerWebhookUpdateBurst              int
	triggerWebhookUpdateMaxBody            string
	triggerWebhookUpdateReplayWindow       int
	triggerWebhookTestSendSample           string
	triggerWebhookTestSendPayloadFile      string
	triggerWebhookTestSendType             string
	triggerWebhookTestSendSubject          string
	triggerWebhookTestSendYes              bool
	triggerWebhookTestSendIsTTY                      = util.IsTerminal
	triggerWebhookTestSendStdin            io.Reader = os.Stdin
)

const triggerWebhookTestSendMaxPayloadFileBytes = 1024 * 1024

const defaultToSelfWebhookMessage = "Webhook event received."

var triggerWebhookCmd = &cobra.Command{
	Use:   "webhook",
	Short: "Manage project webhook endpoints",
	Long:  `Create, inspect, list, and delete signed webhook ingress endpoints for the current project.`,
}

var triggerWebhookCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a webhook endpoint and display its one-time signing secret",
	Long: `Create a signed webhook endpoint for the current project, optionally pairing it
with a default message trigger in the same transaction.

The Hub generates a 32-byte base64url HMAC signing secret and returns it ONCE in
this command's output. Save it immediately — subsequent list and read operations
never return the secret.

One-call endpoint + default trigger:
  Pass --agent <name|id> --message <text> (or --to-self --message <text> inside
  an agent container, resolved strictly from the caller's authenticated Hub
  identity) with optional --interrupt and --wake to create the endpoint and a
  default webhook.received message trigger named after the endpoint in a single
  transaction under the same authority checks as two separate calls.

Data visibility & payload limits:
  - Note: anyone with read access to this project's triggers can read bodies sent here.
  - Requests must be application/json with a body of at most 64 KiB by default,
    configurable up to 1 MiB via --max-body (HTTP 413 above the endpoint limit;
    ensure any reverse proxy in front of the Hub permits bodies up to your
    configured --max-body).
  - Running this command in agent mode prints the one-time secret into the agent's
    transcript; agent-owned endpoints are isolated so the secret only reaches
    triggers on that agent's own endpoint.

Sender signing contracts and examples:

  1. scion_v1 (default; replay-protected):
     Senders sign the newline-delimited canonical string:
       signed = "v1\n" + t + "\n" + X-Scion-Delivery + "\n" + X-Scion-Event + "\n" + X-Scion-Subject + "\n" + body
     (use an empty string for any optional X-Scion-* header not sent; t must be
     within --replay-window seconds of Hub time, default 300s) and send:
       X-Scion-Signature: t=<unix_seconds>,v1=<hex_hmac_sha256>

     Example (curl + openssl):
       HOOK_URL="https://hub.example.com/api/v1/hooks/<endpoint-id>"
       SECRET="<one-time-secret>"
       TS="$(date +%s)"
       DELIVERY="$(uuidgen 2>/dev/null || date +%s%N)"
       # X-Scion-Event: <name> sets event.type=webhook.<name> (default webhook.received rules then stop matching; use --type webhook.<name>)
       EVENT=""
       # X-Scion-Subject is stored as event.subject=webhook:<endpoint-id>/<subject>
       SUBJECT=""
       BODY='{"status":"ok","commit":"abc1234"}'
       SIG="$(printf 'v1\n%s\n%s\n%s\n%s\n%s' "$TS" "$DELIVERY" "$EVENT" "$SUBJECT" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"
       curl -fsS -X POST "$HOOK_URL" \
         -H "Content-Type: application/json" \
         -H "X-Scion-Signature: t=${TS},v1=${SIG}" \
         -H "X-Scion-Delivery: ${DELIVERY}" \
         -H "X-Scion-Event: ${EVENT}" \
         -H "X-Scion-Subject: ${SUBJECT}" \
         --data-raw "$BODY"

  2. github_v1 (GitHub repository webhooks; message triggers only, not replay-protected):
     GitHub signs only the raw body with HMAC-SHA256 in X-Hub-Signature-256;
     X-GitHub-Event sets event.type to webhook.<event> and X-GitHub-Delivery
     provides deduplication. Use --subject-path (e.g. /repository/full_name) to
     lift a subject from the signed JSON body.

     Example (curl + openssl):
       HOOK_URL="https://hub.example.com/api/v1/hooks/<endpoint-id>"
       SECRET="<one-time-secret>"
       DELIVERY="$(uuidgen 2>/dev/null || date +%s%N)"
       BODY='{"action":"opened","repository":{"full_name":"org/repo"}}'
       SIG="$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"
       curl -fsS -X POST "$HOOK_URL" \
         -H "Content-Type: application/json" \
         -H "X-Hub-Signature-256: sha256=${SIG}" \
         -H "X-GitHub-Event: issues" \
         -H "X-GitHub-Delivery: ${DELIVERY}" \
         --data-raw "$BODY"

  3. stripe_v1 (Stripe webhooks; replay-protected):
     Senders sign "<t>.<body>" with HMAC-SHA256 and send Stripe-Signature.
     Default routing hints lift event.type from /type, dedup from /id, and
     subject from /data/object/id (override with --type-path/--dedup-path/--subject-path).

     Example (curl + openssl):
       HOOK_URL="https://hub.example.com/api/v1/hooks/<endpoint-id>"
       SECRET="<one-time-secret>"
       TS="$(date +%s)"
       BODY='{"id":"evt_123","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}'
       SIG="$(printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"
       curl -fsS -X POST "$HOOK_URL" \
         -H "Content-Type: application/json" \
         -H "Stripe-Signature: t=${TS},v1=${SIG}" \
         --data-raw "$BODY"

  Note: X-Scion-Event: <name> sets event.type to webhook.<name>; match it with
  scion trigger create --type webhook.<name> (default triggers match webhook.received).
  X-GitHub-Event (for github_v1) and --type-path (for routing hints) set
  event.type to webhook.<name> in the same way.
  Do not send an Authorization header to an HMAC endpoint — an invalid credential
  is refused with 401 before the HMAC signature is checked.`,
	RunE: runTriggerWebhookCreate,
}

var triggerWebhookGetCmd = &cobra.Command{
	Use:   "get <id|name>",
	Short: "Get a webhook endpoint",
	Long:  `Display detailed configuration and ingress counters for a webhook endpoint (never its signing secret).`,
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerWebhookGet,
}

var triggerWebhookListCmd = &cobra.Command{
	Use:   "list",
	Short: "List webhook endpoints",
	Long:  `List webhook endpoints for the current project. When called in agent mode, only endpoints owned by the calling agent are shown.`,
	RunE:  runTriggerWebhookList,
}

var triggerWebhookDeleteCmd = &cobra.Command{
	Use:   "delete <id|name>",
	Short: "Delete a webhook endpoint",
	Long:  `Delete a webhook endpoint and pause any active triggers attached to it (status_reason=source_deleted).`,
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerWebhookDelete,
}

var triggerWebhookUpdateCmd = &cobra.Command{
	Use:   "update <id|name>",
	Short: "Update a webhook endpoint",
	Long:  `Update a webhook endpoint's description, status (active or disabled), or agent binding.`,
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerWebhookUpdate,
}

var triggerWebhookDisableCmd = &cobra.Command{
	Use:   "disable <id|name>",
	Short: "Disable a webhook endpoint",
	Long:  `Disable a webhook endpoint so incoming webhook deliveries return 404. Already-queued events continue processing.`,
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerWebhookDisable,
}

var triggerWebhookEnableCmd = &cobra.Command{
	Use:   "enable <id|name>",
	Short: "Enable a disabled webhook endpoint",
	Long:  `Re-enable a disabled webhook endpoint so incoming webhook deliveries are accepted again.`,
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerWebhookEnable,
}

var triggerWebhookRotateSecretCmd = &cobra.Command{
	Use:   "rotate-secret <id|name>",
	Short: "Rotate a webhook endpoint's signing secret",
	Long: `Generate and activate a new HMAC signing secret version for a webhook endpoint.

The new secret is displayed ONCE in this command's output. The previous secret
version remains accepted alongside the new secret for a 24-hour grace window,
after which maintenance deletes the retired secret row. Rotating again within
24h retires the older secret immediately.`,
	Args: cobra.ExactArgs(1),
	RunE: runTriggerWebhookRotateSecret,
}

// listAllWebhookEndpoints drains every cursor page matching baseOpts and
// returns a single aggregated response with NextCursor cleared.
func listAllWebhookEndpoints(ctx context.Context, svc hubclient.WebhookEndpointService, baseOpts *hubclient.ListWebhookEndpointsOptions) (*hubclient.ListWebhookEndpointsResponse, error) {
	var opts hubclient.ListWebhookEndpointsOptions
	if baseOpts != nil {
		opts = *baseOpts
	}
	if opts.Page.Limit <= 0 {
		opts.Page.Limit = triggerCLIMaxPageLimit
	}
	var agg *hubclient.ListWebhookEndpointsResponse
	seenCursors := map[string]bool{}
	for {
		page, err := svc.List(ctx, &opts)
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("empty response from hub")
		}
		if agg == nil {
			cp := *page
			cp.Endpoints = append([]hubclient.WebhookEndpoint(nil), page.Endpoints...)
			agg = &cp
		} else {
			agg.Endpoints = append(agg.Endpoints, page.Endpoints...)
		}
		if page.NextCursor == "" || seenCursors[page.NextCursor] {
			agg.NextCursor = ""
			return agg, nil
		}
		seenCursors[page.NextCursor] = true
		opts.Page.Cursor = page.NextCursor
	}
}

// resolveWebhookEndpointIDOrName resolves an endpoint UUID, exact name, or unique ID prefix to a full UUID.
func resolveWebhookEndpointIDOrName(ctx context.Context, hubCtx *HubContext, projectID, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", newUsageError("webhook endpoint ID or name is required")
	}
	if uuid.Validate(ref) == nil {
		return ref, nil
	}

	svc := hubCtx.Client.WebhookEndpoints(projectID)
	nameResp, err := svc.List(ctx, &hubclient.ListWebhookEndpointsOptions{
		Name: ref,
		Page: apiclient.PageOptions{Limit: 1},
	})
	if err != nil {
		return "", wrapTriggerHubError(hubCtx, fmt.Errorf("failed to list webhook endpoints for resolution: %w", err))
	}
	if nameResp == nil {
		return "", wrapTriggerHubError(hubCtx, fmt.Errorf("failed to list webhook endpoints for resolution: %w", errors.New("empty response from hub")))
	}
	for _, ep := range nameResp.Endpoints {
		if ep.Name == ref {
			return ep.ID, nil
		}
	}

	resp, err := listAllWebhookEndpoints(ctx, svc, nil)
	if err != nil {
		return "", wrapTriggerHubError(hubCtx, fmt.Errorf("failed to list webhook endpoints for resolution: %w", err))
	}

	for _, ep := range resp.Endpoints {
		if ep.Name == ref {
			return ep.ID, nil
		}
	}

	var prefixMatches []string
	for _, ep := range resp.Endpoints {
		if strings.HasPrefix(ep.ID, ref) {
			prefixMatches = append(prefixMatches, ep.ID)
		}
	}

	switch len(prefixMatches) {
	case 0:
		if isCallerScopedTriggerView(hubCtx, resp.Scope) {
			return "", fmt.Errorf("no webhook endpoint owned by this agent found matching %q (endpoints owned by another principal are hidden from agent callers)", ref)
		}
		return "", fmt.Errorf("no webhook endpoint found matching %q", ref)
	case 1:
		return prefixMatches[0], nil
	default:
		return "", fmt.Errorf("ambiguous webhook endpoint ID prefix %q matches %d endpoints: %s", ref, len(prefixMatches), strings.Join(prefixMatches, ", "))
	}
}

func parseTriggerByteSize(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	upper := strings.ToUpper(s)
	mult := 1
	numStr := s
	switch {
	case strings.HasSuffix(upper, "KIB"):
		mult = 1024
		numStr = strings.TrimSpace(s[:len(s)-3])
	case strings.HasSuffix(upper, "KB"):
		mult = 1000
		numStr = strings.TrimSpace(s[:len(s)-2])
	case strings.HasSuffix(upper, "MIB"):
		mult = 1024 * 1024
		numStr = strings.TrimSpace(s[:len(s)-3])
	case strings.HasSuffix(upper, "MB"):
		mult = 1000 * 1000
		numStr = strings.TrimSpace(s[:len(s)-2])
	case strings.HasSuffix(upper, "B"):
		numStr = strings.TrimSpace(s[:len(s)-1])
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	if mult > 1 && n > math.MaxInt/mult {
		return 0, fmt.Errorf("byte size %q overflows", raw)
	}
	return n * mult, nil
}

func buildCreateWebhookEndpointRequest() (*hubclient.CreateWebhookEndpointRequest, error) {
	name := strings.TrimSpace(triggerWebhookName)
	if name == "" {
		return nil, newUsageError("--name is required")
	}

	authMode := strings.TrimSpace(triggerWebhookAuth)
	if authMode != "" && authMode != "hmac" && authMode != "hub_token" {
		return nil, newUsageError("--auth must be hmac or hub_token, got %q", authMode)
	}
	sigMode := strings.TrimSpace(triggerWebhookSignatureMode)
	if sigMode != "" && sigMode != "scion_v1" && sigMode != "github_v1" && sigMode != "stripe_v1" {
		return nil, newUsageError("--signature-mode must be scion_v1, github_v1, or stripe_v1, got %q", sigMode)
	}
	typePath := strings.TrimSpace(triggerWebhookTypePath)
	subjectPath := strings.TrimSpace(triggerWebhookSubjectPath)
	dedupPath := strings.TrimSpace(triggerWebhookDedupPath)
	maxBodyBytes, err := parseTriggerByteSize(triggerWebhookMaxBody)
	if err != nil {
		return nil, newUsageError("invalid --max-body: %v", err)
	}
	if triggerWebhookRate < 0 || triggerWebhookBurst < 0 {
		return nil, newUsageError("--rate and --burst must be non-negative")
	}
	if triggerWebhookReplayWindow < 0 {
		return nil, newUsageError("--replay-window must be non-negative")
	}

	agentRef := strings.TrimSpace(triggerWebhookAgent)
	bindRef := strings.TrimSpace(triggerWebhookBind)
	if agentRef != "" && triggerWebhookToSelf {
		return nil, newUsageError("--agent and --to-self cannot be used together")
	}
	if bindRef != "" && triggerWebhookToSelf {
		return nil, newUsageError("--bind and --to-self cannot be used together")
	}
	if triggerWebhookPersistent && !triggerWebhookToSelf && bindRef == "" {
		return nil, newUsageError("--persistent requires --to-self or --bind")
	}

	hasTriggerOpts := strings.TrimSpace(triggerWebhookMessage) != "" || triggerWebhookInterrupt || triggerWebhookWake
	if agentRef != "" && strings.TrimSpace(triggerWebhookMessage) == "" {
		return nil, newUsageError("--message is required when --agent is set")
	}
	if bindRef != "" && agentRef == "" && hasTriggerOpts && strings.TrimSpace(triggerWebhookMessage) == "" {
		return nil, newUsageError("--message is required when --interrupt or --wake is set")
	}
	if !triggerWebhookToSelf && agentRef == "" && bindRef == "" && hasTriggerOpts {
		return nil, newUsageError("--agent, --bind, or --to-self is required when --message, --interrupt, or --wake is set")
	}

	req := &hubclient.CreateWebhookEndpointRequest{
		Name:                name,
		Description:         triggerWebhookDescription,
		AuthMode:            authMode,
		AllowProjectAgents:  triggerWebhookAllowProjectAgents,
		SignatureMode:       sigMode,
		MaxBodyBytes:        maxBodyBytes,
		ReplayWindowSeconds: triggerWebhookReplayWindow,
	}
	if typePath != "" || subjectPath != "" || dedupPath != "" {
		req.RoutingHints = &hubclient.WebhookEndpointRoutingHints{
			TypePath:    typePath,
			SubjectPath: subjectPath,
			DedupPath:   dedupPath,
		}
	}
	if triggerWebhookRate > 0 || triggerWebhookBurst > 0 {
		req.RateLimit = &hubclient.WebhookEndpointRateLimitSpec{
			PerSecond: triggerWebhookRate,
			Burst:     triggerWebhookBurst,
		}
	}

	if triggerWebhookToSelf {
		req.BoundAgentID = "self"
		req.BoundLifetime = "agent"
		if triggerWebhookPersistent {
			req.BoundLifetime = "persistent"
		}
		msg := triggerWebhookMessage
		if strings.TrimSpace(msg) == "" {
			msg = defaultToSelfWebhookMessage
		}
		req.DefaultTrigger = &hubclient.WebhookEndpointDefaultTriggerSpec{
			ToSelf:    true,
			Message:   msg,
			Interrupt: triggerWebhookInterrupt,
			Wake:      triggerWebhookWake,
		}
		return req, nil
	}

	if bindRef != "" {
		req.BoundAgentID = bindRef
		req.BoundLifetime = "agent"
		if triggerWebhookPersistent {
			req.BoundLifetime = "persistent"
		}
	}

	if agentRef != "" || (bindRef != "" && strings.TrimSpace(triggerWebhookMessage) != "") {
		dt := &hubclient.WebhookEndpointDefaultTriggerSpec{
			Message:   triggerWebhookMessage,
			Interrupt: triggerWebhookInterrupt,
			Wake:      triggerWebhookWake,
		}
		if agentRef != "" {
			if uuid.Validate(agentRef) == nil {
				dt.AgentID = agentRef
			} else {
				dt.AgentName = agentRef
			}
		}
		req.DefaultTrigger = dt
	}
	return req, nil
}

func webhookEndpointBoundLabel(ep *hubclient.WebhookEndpoint) string {
	if ep == nil || ep.BoundAgent == nil {
		return ""
	}
	if ep.BoundAgent.Name != "" {
		return ep.BoundAgent.Name
	}
	return ep.BoundAgent.ID
}

func webhookEndpointLifetimeSummary(ep *hubclient.WebhookEndpoint) string {
	label := webhookEndpointBoundLabel(ep)
	if label == "" || ep.BoundLifetime == "" {
		return ""
	}
	switch ep.BoundLifetime {
	case "agent":
		return fmt.Sprintf("deleted with agent %s", triggerTerminalText(label, false))
	case "persistent":
		return fmt.Sprintf("survives agent %s; unbound when deleted", triggerTerminalText(label, false))
	default:
		return triggerTerminalText(ep.BoundLifetime, false)
	}
}

func runTriggerWebhookCreate(cmd *cobra.Command, args []string) error {
	req, err := buildCreateWebhookEndpointRequest()
	if err != nil {
		return err
	}

	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	created, err := hubCtx.Client.WebhookEndpoints(projectID).Create(ctx, req)
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to create webhook endpoint: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(created)
	}

	fmt.Printf("Webhook endpoint created: %s\n", triggerTerminalText(created.ID, false))
	fmt.Printf("  Name:           %s\n", triggerTerminalText(created.Name, false))
	fmt.Printf("  URL:            %s\n", triggerTerminalText(created.URL, false))
	fmt.Printf("  Signature Mode: %s\n", triggerTerminalText(created.SignatureMode, false))
	if created.Secret != "" {
		fmt.Printf("  Secret:         %s\n", created.Secret)
	}
	if life := webhookEndpointLifetimeSummary(&created.WebhookEndpoint); life != "" {
		fmt.Printf("  Lifetime:       %s\n", life)
	}
	if created.TriggerID != "" {
		fmt.Printf("  Trigger:        %s\n", triggerTerminalText(created.TriggerID, false))
		if created.Trigger != nil {
			agentLabel := created.Trigger.Action.AgentName
			if agentLabel == "" {
				agentLabel = created.Trigger.Action.AgentID
			}
			if agentLabel != "" {
				fmt.Printf("  Target Agent:   %s\n", triggerTerminalText(agentLabel, false))
			}
		}
	}
	fmt.Println()
	if created.Secret != "" {
		fmt.Println("Warning: save this signing secret now; it is shown only once and cannot be retrieved later.")
	}
	fmt.Println("Note: anyone with read access to this project's triggers can read bodies sent here.")
	return nil
}

func runTriggerWebhookGet(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, err := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, args[0])
	if err != nil {
		return err
	}

	ep, err := hubCtx.Client.WebhookEndpoints(projectID).Get(ctx, fullID)
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to get webhook endpoint: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(ep)
	}

	printWebhookEndpointDetail(ep)
	return nil
}

func printWebhookEndpointDetail(ep *hubclient.WebhookEndpoint) {
	fmt.Printf("Webhook Endpoint: %s\n", triggerTerminalText(ep.ID, false))
	fmt.Printf("  Name:           %s\n", triggerTerminalText(ep.Name, false))
	if ep.Description != "" {
		fmt.Printf("  Description:    %s\n", triggerTerminalText(ep.Description, false))
	}
	fmt.Printf("  Project:        %s\n", triggerTerminalText(ep.ProjectID, false))
	fmt.Printf("  Status:         %s\n", triggerTerminalText(ep.Status, false))
	fmt.Printf("  URL:            %s\n", triggerTerminalText(ep.URL, false))
	fmt.Printf("  Signature Mode: %s\n", triggerTerminalText(ep.SignatureMode, false))
	if ep.RoutingHints != nil {
		if ep.RoutingHints.TypePath != "" {
			fmt.Printf("  Type Path:      %s\n", triggerTerminalText(ep.RoutingHints.TypePath, false))
		}
		if ep.RoutingHints.SubjectPath != "" {
			fmt.Printf("  Subject Path:   %s\n", triggerTerminalText(ep.RoutingHints.SubjectPath, false))
		}
		if ep.RoutingHints.DedupPath != "" {
			fmt.Printf("  Dedup Path:     %s\n", triggerTerminalText(ep.RoutingHints.DedupPath, false))
		}
	}
	fmt.Printf("  Secret Version: %d\n", ep.SecretVersion)
	if ep.SecretRotatedAt != nil {
		fmt.Printf("  Secret Rotated: %s\n", clitime.Format(*ep.SecretRotatedAt, clitime.Full))
	}
	if life := webhookEndpointLifetimeSummary(ep); life != "" {
		fmt.Printf("  Bound Agent:    %s\n", triggerTerminalText(webhookEndpointBoundLabel(ep), false))
		fmt.Printf("  Lifetime:       %s\n", life)
	}
	fmt.Printf("  Received:       %d (rejected: %d)\n", ep.ReceiveCount, ep.RejectCount)
	lastRecv := "-"
	if ep.LastReceivedAt != nil {
		lastRecv = clitime.Format(*ep.LastReceivedAt, clitime.Full)
	}
	fmt.Printf("  Last Received:  %s\n", lastRecv)
	fmt.Printf("  Created:        %s\n", clitime.Format(ep.CreatedAt, clitime.Full))
	if sample := buildWebhookSampleCurl(ep.AuthMode, ep.SignatureMode, ep.URL); sample != "" {
		fmt.Println("\nSample curl:")
		for _, line := range strings.Split(sample, "\n") {
			fmt.Printf("  %s\n", line)
		}
	}
}

// escapeShellDoubleQuoted escapes characters that are special inside POSIX
// double-quoted shell strings (`\`, `"`, `$`, and “ ` “).
func escapeShellDoubleQuoted(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(s)
}

// buildWebhookSampleCurl builds a ready-to-run sample curl command for a
// webhook endpoint without embedding any signing secret (uses $SECRET for HMAC
// modes and $SCION_TOKEN for hub_token). Pinned to
// pkg/hub/trigger/testdata/webhook-sample-curl-snippets.json.
func buildWebhookSampleCurl(authMode, signatureMode, hookURL string) string {
	quotedURL := fmt.Sprintf(`HOOK_URL="%s"`, escapeShellDoubleQuoted(hookURL))
	if authMode == "hub_token" {
		return strings.Join([]string{
			`# export SCION_TOKEN="<your-hub-token>"`,
			quotedURL,
			`DELIVERY="$(uuidgen 2>/dev/null || date +%s%N)"`,
			`EVENT=""`,
			`SUBJECT=""`,
			`BODY='{"status":"ok","commit":"abc1234"}'`,
			`curl -fsS -X POST "$HOOK_URL" \`,
			`  -H "Content-Type: application/json" \`,
			`  -H "Authorization: Bearer ${SCION_TOKEN}" \`,
			`  -H "X-Scion-Delivery: ${DELIVERY}" \`,
			`  -H "X-Scion-Event: ${EVENT}" \`,
			`  -H "X-Scion-Subject: ${SUBJECT}" \`,
			`  --data-raw "$BODY"`,
		}, "\n")
	}
	mode := signatureMode
	if mode == "" {
		mode = "scion_v1"
	}
	switch mode {
	case "scion_v1":
		return strings.Join([]string{
			`# export SECRET="<your-signing-secret>"`,
			quotedURL,
			`TS="$(date +%s)"`,
			`DELIVERY="$(uuidgen 2>/dev/null || date +%s%N)"`,
			`# X-Scion-Event: <name> sets event.type=webhook.<name> (default webhook.received rules then stop matching; use --type webhook.<name>)`,
			`EVENT=""`,
			`# X-Scion-Subject is stored as event.subject=webhook:<endpoint-id>/<subject>`,
			`SUBJECT=""`,
			`BODY='{"status":"ok","commit":"abc1234"}'`,
			`SIG="$(printf 'v1\n%s\n%s\n%s\n%s\n%s' "$TS" "$DELIVERY" "$EVENT" "$SUBJECT" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"`,
			`curl -fsS -X POST "$HOOK_URL" \`,
			`  -H "Content-Type: application/json" \`,
			`  -H "X-Scion-Signature: t=${TS},v1=${SIG}" \`,
			`  -H "X-Scion-Delivery: ${DELIVERY}" \`,
			`  -H "X-Scion-Event: ${EVENT}" \`,
			`  -H "X-Scion-Subject: ${SUBJECT}" \`,
			`  --data-raw "$BODY"`,
		}, "\n")
	case "github_v1":
		return strings.Join([]string{
			`# export SECRET="<your-signing-secret>"`,
			quotedURL,
			`DELIVERY="$(uuidgen 2>/dev/null || date +%s%N)"`,
			`BODY='{"action":"opened","repository":{"full_name":"org/repo"}}'`,
			`SIG="$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"`,
			`curl -fsS -X POST "$HOOK_URL" \`,
			`  -H "Content-Type: application/json" \`,
			`  -H "X-Hub-Signature-256: sha256=${SIG}" \`,
			`  -H "X-GitHub-Event: issues" \`,
			`  -H "X-GitHub-Delivery: ${DELIVERY}" \`,
			`  --data-raw "$BODY"`,
		}, "\n")
	case "stripe_v1":
		return strings.Join([]string{
			`# export SECRET="<your-signing-secret>"`,
			quotedURL,
			`TS="$(date +%s)"`,
			`BODY='{"id":"evt_123","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}'`,
			`SIG="$(printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')"`,
			`curl -fsS -X POST "$HOOK_URL" \`,
			`  -H "Content-Type: application/json" \`,
			`  -H "Stripe-Signature: t=${TS},v1=${SIG}" \`,
			`  --data-raw "$BODY"`,
		}, "\n")
	default:
		return ""
	}
}

func runTriggerWebhookList(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	opts := &hubclient.ListWebhookEndpointsOptions{
		Status:       strings.TrimSpace(triggerWebhookListStatus),
		BoundAgentID: strings.TrimSpace(triggerWebhookListBound),
	}
	resp, err := listAllWebhookEndpoints(ctx, hubCtx.Client.WebhookEndpoints(projectID), opts)
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to list webhook endpoints: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(resp)
	}

	callerScoped := isCallerScopedTriggerView(hubCtx, resp.Scope)
	if len(resp.Endpoints) == 0 {
		if callerScoped {
			fmt.Println("No webhook endpoints owned by this agent (other project endpoints are hidden).")
		} else {
			fmt.Println("No webhook endpoints found.")
		}
		return nil
	}

	if callerScoped {
		fmt.Println("Note: showing only webhook endpoints owned by this agent (other project endpoints are hidden).")
		fmt.Println()
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tNAME\tSTATUS\tMODE\tURL\tRECEIVED\tLAST RECEIVED")
	for _, ep := range resp.Endpoints {
		shortID := ep.ID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		lastRecv := "-"
		if ep.LastReceivedAt != nil {
			lastRecv = clitime.Ago(*ep.LastReceivedAt)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			triggerTerminalText(shortID, false),
			triggerTerminalText(ep.Name, false),
			triggerTerminalText(ep.Status, false),
			triggerTerminalText(ep.SignatureMode, false),
			triggerTerminalText(ep.URL, false),
			ep.ReceiveCount,
			lastRecv,
		)
	}
	_ = w.Flush()
	return nil
}

func runTriggerWebhookDelete(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, err := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, args[0])
	if err != nil {
		return err
	}

	if err := hubCtx.Client.WebhookEndpoints(projectID).Delete(ctx, fullID); err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to delete webhook endpoint: %w", err))
	}

	return outputTriggerActionResult(ActionResult{
		Status:  "ok",
		Command: "trigger webhook delete",
		Message: fmt.Sprintf("Webhook endpoint %s deleted.", fullID),
	})
}

func buildUpdateWebhookEndpointRequest(cmd *cobra.Command) (*hubclient.UpdateWebhookEndpointRequest, error) {
	req := &hubclient.UpdateWebhookEndpointRequest{}
	changed := false

	if cmd.Flags().Changed("description") {
		d := triggerWebhookUpdateDescription
		req.Description = &d
		changed = true
	}
	if cmd.Flags().Changed("status") {
		st := strings.TrimSpace(triggerWebhookUpdateStatus)
		if st != "active" && st != "disabled" {
			return nil, newUsageError("--status must be 'active' or 'disabled'")
		}
		req.Status = &st
		changed = true
	}
	if cmd.Flags().Changed("auth") {
		authMode := strings.TrimSpace(triggerWebhookUpdateAuth)
		if authMode != "hmac" && authMode != "hub_token" {
			return nil, newUsageError("--auth must be hmac or hub_token, got %q", authMode)
		}
		req.AuthMode = &authMode
		changed = true
	}
	if cmd.Flags().Changed("allow-project-agents") {
		v := triggerWebhookUpdateAllowProjectAgents
		req.AllowProjectAgents = &v
		changed = true
	}
	if cmd.Flags().Changed("signature-mode") {
		sigMode := strings.TrimSpace(triggerWebhookUpdateSignatureMode)
		if sigMode != "scion_v1" && sigMode != "github_v1" && sigMode != "stripe_v1" {
			return nil, newUsageError("--signature-mode must be scion_v1, github_v1, or stripe_v1, got %q", sigMode)
		}
		req.SignatureMode = &sigMode
		changed = true
	}
	if cmd.Flags().Changed("type-path") || cmd.Flags().Changed("subject-path") || cmd.Flags().Changed("dedup-path") {
		rh := &hubclient.WebhookEndpointRoutingHintsPatch{}
		if cmd.Flags().Changed("type-path") {
			v := strings.TrimSpace(triggerWebhookUpdateTypePath)
			rh.TypePath = &v
		}
		if cmd.Flags().Changed("subject-path") {
			v := strings.TrimSpace(triggerWebhookUpdateSubjectPath)
			rh.SubjectPath = &v
		}
		if cmd.Flags().Changed("dedup-path") {
			v := strings.TrimSpace(triggerWebhookUpdateDedupPath)
			rh.DedupPath = &v
		}
		req.RoutingHints = rh
		changed = true
	}
	if cmd.Flags().Changed("rate") || cmd.Flags().Changed("burst") {
		if triggerWebhookUpdateRate < 0 || triggerWebhookUpdateBurst < 0 {
			return nil, newUsageError("--rate and --burst must be non-negative")
		}
		req.RateLimit = &hubclient.WebhookEndpointRateLimitSpec{
			PerSecond: triggerWebhookUpdateRate,
			Burst:     triggerWebhookUpdateBurst,
		}
		changed = true
	}
	if cmd.Flags().Changed("max-body") {
		maxBodyBytes, err := parseTriggerByteSize(triggerWebhookUpdateMaxBody)
		if err != nil {
			return nil, newUsageError("invalid --max-body: %v", err)
		}
		req.MaxBodyBytes = &maxBodyBytes
		changed = true
	}
	if cmd.Flags().Changed("replay-window") {
		if triggerWebhookUpdateReplayWindow < 0 {
			return nil, newUsageError("--replay-window must be non-negative")
		}
		win := triggerWebhookUpdateReplayWindow
		req.ReplayWindowSeconds = &win
		changed = true
	}
	if triggerWebhookUpdateUnbind && strings.TrimSpace(triggerWebhookUpdateBind) != "" {
		return nil, newUsageError("--bind and --unbind cannot be used together")
	}
	if triggerWebhookUpdatePersistent && triggerWebhookUpdateAgentLife {
		return nil, newUsageError("--persistent and --agent-lifetime cannot be used together")
	}
	if triggerWebhookUpdateUnbind {
		empty := ""
		req.BoundAgentID = &empty
		req.BoundLifetime = &empty
		changed = true
	} else {
		if cmd.Flags().Changed("bind") {
			b := strings.TrimSpace(triggerWebhookUpdateBind)
			if b != "" && !triggerWebhookUpdatePersistent && !triggerWebhookUpdateAgentLife {
				return nil, newUsageError("--bind requires --persistent or --agent-lifetime (specify the binding lifetime, e.g. --bind %s --persistent)", b)
			}
			req.BoundAgentID = &b
			changed = true
		}
		if triggerWebhookUpdatePersistent {
			l := "persistent"
			req.BoundLifetime = &l
			changed = true
		} else if triggerWebhookUpdateAgentLife {
			l := "agent"
			req.BoundLifetime = &l
			changed = true
		}
	}
	if !changed {
		return nil, newUsageError("specify at least one field to update (--description, --status, --auth, --allow-project-agents, --signature-mode, --type-path, --subject-path, --dedup-path, --rate, --burst, --max-body, --replay-window, --bind, --unbind, --persistent, --agent-lifetime)")
	}
	return req, nil
}

func runTriggerWebhookUpdate(cmd *cobra.Command, args []string) error {
	req, err := buildUpdateWebhookEndpointRequest(cmd)
	if err != nil {
		return err
	}

	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, err := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, args[0])
	if err != nil {
		return err
	}

	updated, err := hubCtx.Client.WebhookEndpoints(projectID).Update(ctx, fullID, req)
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to update webhook endpoint: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(updated)
	}
	printWebhookEndpointDetail(updated)
	return nil
}

func runTriggerWebhookSetStatus(cmd *cobra.Command, args []string, status, verb string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, err := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, args[0])
	if err != nil {
		return err
	}

	updated, err := hubCtx.Client.WebhookEndpoints(projectID).Update(ctx, fullID, &hubclient.UpdateWebhookEndpointRequest{
		Status: &status,
	})
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to %s webhook endpoint: %w", verb, err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(updated)
	}
	return outputTriggerActionResult(ActionResult{
		Status:  "ok",
		Command: "trigger webhook " + verb,
		Message: fmt.Sprintf("Webhook endpoint %s %sd.", fullID, verb),
	})
}

func runTriggerWebhookDisable(cmd *cobra.Command, args []string) error {
	return runTriggerWebhookSetStatus(cmd, args, "disabled", "disable")
}

func runTriggerWebhookEnable(cmd *cobra.Command, args []string) error {
	return runTriggerWebhookSetStatus(cmd, args, "active", "enable")
}

func runTriggerWebhookRotateSecret(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, err := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, args[0])
	if err != nil {
		return err
	}

	rotated, err := hubCtx.Client.WebhookEndpoints(projectID).RotateSecret(ctx, fullID)
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to rotate webhook endpoint secret: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(rotated)
	}

	fmt.Printf("Webhook endpoint secret rotated: %s\n", triggerTerminalText(rotated.ID, false))
	fmt.Printf("  Name:           %s\n", triggerTerminalText(rotated.Name, false))
	fmt.Printf("  Secret Version: %d\n", rotated.SecretVersion)
	fmt.Printf("  Secret:         %s\n", rotated.Secret)
	if !rotated.GraceWindowExpires.IsZero() {
		fmt.Printf("  Grace Until:    %s (previous secret remains accepted until then)\n", clitime.Format(rotated.GraceWindowExpires, clitime.Full))
	}
	fmt.Println()
	fmt.Println("Warning: save this signing secret now; it is shown only once and cannot be retrieved later.")
	return nil
}

var triggerWebhookTestSendCmd = &cobra.Command{
	Use:   "test-send <endpoint-id-or-name>",
	Short: "Send a signed live test event through a webhook endpoint",
	Long: `Send a live test webhook event through the endpoint's real ingress verifier
and trigger dispatcher.

The Hub signs the delivery with the endpoint's current secret (or uses your
authenticated Hub identity on hub_token endpoints), marks the event with
attributes.test=true, test_by, remote_ip=internal, and a test-<uuid> delivery
ID, and executes matching triggers for real.

In non-interactive mode (without a TTY), --yes is required.`,
	Args: cobra.ExactArgs(1),
	RunE: runTriggerWebhookTestSend,
}

func runTriggerWebhookTestSend(cmd *cobra.Command, args []string) error {
	pf := strings.TrimSpace(triggerWebhookTestSendPayloadFile)
	if pf == "-" && !triggerWebhookTestSendYes {
		return newUsageError("--yes is required when reading payload from stdin (--payload-file -)")
	}

	var rawPayload json.RawMessage
	if pf != "" {
		var (
			data []byte
			rErr error
		)
		if pf == "-" {
			data, rErr = io.ReadAll(io.LimitReader(triggerWebhookTestSendStdin, triggerWebhookTestSendMaxPayloadFileBytes+1))
		} else {
			f, oErr := os.Open(pf)
			if oErr != nil {
				return fmt.Errorf("failed to open --payload-file %q: %w", pf, oErr)
			}
			data, rErr = io.ReadAll(io.LimitReader(f, triggerWebhookTestSendMaxPayloadFileBytes+1))
			_ = f.Close()
		}
		if rErr != nil {
			return fmt.Errorf("failed to read --payload-file: %w", rErr)
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) > triggerWebhookTestSendMaxPayloadFileBytes {
			return newUsageError("payload exceeds maximum size of %d bytes", triggerWebhookTestSendMaxPayloadFileBytes)
		}
		if len(trimmed) == 0 || !json.Valid(trimmed) || trimmed[0] != '{' {
			return newUsageError("payload must be a valid JSON object")
		}
		rawPayload = json.RawMessage(trimmed)
	}

	if !triggerWebhookTestSendYes && !triggerWebhookTestSendIsTTY() {
		return newUsageError("--yes is required in non-interactive mode to send a live test event")
	}

	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	fullID, err := resolveWebhookEndpointIDOrName(ctx, hubCtx, projectID, args[0])
	if err != nil {
		return err
	}

	if !triggerWebhookTestSendYes {
		// Interactive confirmation: preview matched triggers first when payload fits dry-run cap.
		if len(rawPayload) <= triggerSimulateMaxPayloadFileBytes {
			simReq := &hubclient.SimulateTriggersRequest{
				Source:  &hubclient.TriggerSourceSpec{Kind: "webhook", ID: fullID},
				Sample:  strings.TrimSpace(triggerWebhookTestSendSample),
				Type:    strings.TrimSpace(triggerWebhookTestSendType),
				Subject: strings.TrimSpace(triggerWebhookTestSendSubject),
				Payload: rawPayload,
			}
			if simResp, sErr := hubCtx.Client.Triggers(projectID).Simulate(ctx, simReq); sErr == nil && simResp != nil {
				matched := 0
				for _, c := range simResp.Candidates {
					if c.Outcome == "matched" {
						matched++
					}
				}
				fmt.Fprintf(os.Stderr, "Dry-run preview: %d of %d trigger(s) would match.\n", matched, len(simResp.Candidates))
				for _, c := range simResp.Candidates {
					if c.Outcome != "matched" {
						continue
					}
					for _, a := range c.Actions {
						if a.Note != "" {
							fmt.Fprintf(os.Stderr, "  - %s: %s\n", triggerTerminalText(c.Trigger.Name, false), triggerTerminalText(a.Note, false))
						} else {
							fmt.Fprintf(os.Stderr, "  - %s (%s)\n", triggerTerminalText(c.Trigger.Name, false), triggerTerminalText(a.Type, false))
						}
					}
				}
			}
		}
		fmt.Fprintf(os.Stderr, "Send live test event to webhook endpoint %s? [y/N]: ", triggerTerminalText(args[0], false))
		reader := bufio.NewReader(triggerWebhookTestSendStdin)
		line, _ := reader.ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			fmt.Fprintln(os.Stderr, "Aborted.")
			return nil
		}
	}

	resp, err := hubCtx.Client.WebhookEndpoints(projectID).TestSend(ctx, fullID, &hubclient.TestSendWebhookEndpointRequest{
		Sample:  strings.TrimSpace(triggerWebhookTestSendSample),
		Type:    strings.TrimSpace(triggerWebhookTestSendType),
		Subject: strings.TrimSpace(triggerWebhookTestSendSubject),
		Payload: rawPayload,
		Confirm: true,
	})
	if err != nil {
		return wrapTriggerHubError(hubCtx, fmt.Errorf("failed to send live test webhook event: %w", err))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(resp)
	}

	fmt.Printf("Live test event sent (TEST):\n")
	fmt.Printf("  Event ID: %s\n", triggerTerminalText(resp.EventID, false))
	fmt.Printf("  Status:   %s\n", triggerTerminalText(resp.Status, false))
	return nil
}

func bindTriggerWebhookUpdateFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&triggerWebhookUpdateDescription, "description", "", "Updated endpoint description")
	cmd.Flags().StringVar(&triggerWebhookUpdateStatus, "status", "", "Updated endpoint status (active or disabled)")
	cmd.Flags().StringVar(&triggerWebhookUpdateAuth, "auth", "", "Updated authentication mode (hmac or hub_token)")
	cmd.Flags().BoolVar(&triggerWebhookUpdateAllowProjectAgents, "allow-project-agents", false, "Allow any agent in the same project to send to this hub_token endpoint (use --allow-project-agents=false to disable)")
	cmd.Flags().StringVar(&triggerWebhookUpdateSignatureMode, "signature-mode", "", "Updated signature mode (scion_v1, github_v1, or stripe_v1)")
	cmd.Flags().StringVar(&triggerWebhookUpdateTypePath, "type-path", "", "Updated RFC 6901 JSON pointer for event type (pass \"\" to clear)")
	cmd.Flags().StringVar(&triggerWebhookUpdateSubjectPath, "subject-path", "", "Updated RFC 6901 JSON pointer for event subject (pass \"\" to clear)")
	cmd.Flags().StringVar(&triggerWebhookUpdateDedupPath, "dedup-path", "", "Updated RFC 6901 JSON pointer for delivery dedup key (pass \"\" to clear)")
	cmd.Flags().IntVar(&triggerWebhookUpdateRate, "rate", 0, "Updated per-endpoint ingress rate limit in requests/sec (0 = hub default 10)")
	cmd.Flags().IntVar(&triggerWebhookUpdateBurst, "burst", 0, "Updated per-endpoint ingress burst limit (0 = hub default 60)")
	cmd.Flags().StringVar(&triggerWebhookUpdateMaxBody, "max-body", "", "Updated per-endpoint max body size in bytes, KiB, or MiB (e.g. 16384, 64KiB, or 1MiB; max 1MiB)")
	cmd.Flags().IntVar(&triggerWebhookUpdateReplayWindow, "replay-window", 0, "Updated timestamp replay tolerance in seconds (30-900; 0 = default 300)")
	cmd.Flags().StringVar(&triggerWebhookUpdateBind, "bind", "", "Bind the endpoint to an agent name or ID (users only)")
	cmd.Flags().BoolVar(&triggerWebhookUpdateUnbind, "unbind", false, "Clear the endpoint's agent binding (users only)")
	cmd.Flags().BoolVar(&triggerWebhookUpdatePersistent, "persistent", false, "Set bound lifetime to persistent (users only)")
	cmd.Flags().BoolVar(&triggerWebhookUpdateAgentLife, "agent-lifetime", false, "Set bound lifetime to agent (users only)")
}

func init() {
	triggerWebhookCmd.AddCommand(triggerWebhookCreateCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookGetCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookListCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookUpdateCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookDisableCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookEnableCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookRotateSecretCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookTestSendCmd)
	triggerWebhookCmd.AddCommand(triggerWebhookDeleteCmd)

	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookName, "name", "", "Webhook endpoint name (required)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookDescription, "description", "", "Optional endpoint description")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookAuth, "auth", "", "Authentication mode (hmac or hub_token; default hmac)")
	triggerWebhookCreateCmd.Flags().BoolVar(&triggerWebhookAllowProjectAgents, "allow-project-agents", false, "Allow any agent in the same project to send to this hub_token endpoint")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookSignatureMode, "signature-mode", "", "HMAC signature verification mode (scion_v1, github_v1, or stripe_v1; default scion_v1)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookTypePath, "type-path", "", "RFC 6901 JSON pointer into verified body for event type (e.g. /type)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookSubjectPath, "subject-path", "", "RFC 6901 JSON pointer into verified body for event subject (e.g. /data/object/id)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookDedupPath, "dedup-path", "", "RFC 6901 JSON pointer into verified body for delivery dedup key (e.g. /id)")
	triggerWebhookCreateCmd.Flags().IntVar(&triggerWebhookReplayWindow, "replay-window", 0, "Timestamp replay tolerance in seconds (30-900; default 300)")
	triggerWebhookCreateCmd.Flags().IntVar(&triggerWebhookRate, "rate", 0, "Per-endpoint ingress rate limit in requests/sec (0 = hub default 10)")
	triggerWebhookCreateCmd.Flags().IntVar(&triggerWebhookBurst, "burst", 0, "Per-endpoint ingress burst limit (0 = hub default 60)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookMaxBody, "max-body", "", "Per-endpoint max body size in bytes, KiB, or MiB (e.g. 16384, 64KiB, or 1MiB; max 1MiB)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookAgent, "agent", "", "Create a default message trigger targeting this agent name or ID (requires --message)")
	triggerWebhookCreateCmd.Flags().BoolVar(&triggerWebhookToSelf, "to-self", false, "Bind the endpoint to the calling agent via its Hub identity and create a default message trigger to self (deleted with the agent unless --persistent)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookBind, "bind", "", "Bind the endpoint to an agent name or ID (user callers)")
	triggerWebhookCreateCmd.Flags().BoolVar(&triggerWebhookPersistent, "persistent", false, "Keep the bound endpoint when its agent is deleted (unbind instead of deleting; requires --to-self or --bind)")
	triggerWebhookCreateCmd.Flags().StringVar(&triggerWebhookMessage, "message", "", "Message delivered by the default trigger (defaults to 'Webhook event received.' for --to-self)")
	triggerWebhookCreateCmd.Flags().BoolVar(&triggerWebhookInterrupt, "interrupt", false, "Interrupt the target agent when the default trigger fires")
	triggerWebhookCreateCmd.Flags().BoolVar(&triggerWebhookWake, "wake", false, "Resume the target agent if suspended when the default trigger fires")

	triggerWebhookListCmd.Flags().StringVar(&triggerWebhookListStatus, "status", "", "Filter by status (active or disabled)")
	triggerWebhookListCmd.Flags().StringVar(&triggerWebhookListBound, "bound", "", "Filter by bound agent ID or name")

	triggerWebhookTestSendCmd.Flags().StringVar(&triggerWebhookTestSendSample, "sample", "", "Sample payload name to send")
	triggerWebhookTestSendCmd.Flags().StringVar(&triggerWebhookTestSendPayloadFile, "payload-file", "", "Path to a JSON object payload file (use - for stdin)")
	triggerWebhookTestSendCmd.Flags().StringVar(&triggerWebhookTestSendType, "type", "", "Override event type (e.g. deploy.finished)")
	triggerWebhookTestSendCmd.Flags().StringVar(&triggerWebhookTestSendSubject, "subject", "", "Override event subject")
	triggerWebhookTestSendCmd.Flags().BoolVarP(&triggerWebhookTestSendYes, "yes", "y", false, "Confirm sending a live test event without an interactive prompt (required when non-TTY)")

	bindTriggerWebhookUpdateFlags(triggerWebhookUpdateCmd)
}
