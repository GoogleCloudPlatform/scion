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
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/spf13/cobra"
)

const (
	scimDefaultTokenListLimit = 100
	scimDeleteModeDeactivate  = "deactivate"
	scimDeleteModeSafeDelete  = "safe_delete"
)

var (
	hubSCIMSetEnabled            bool
	hubSCIMSetDeleteMode         string
	hubSCIMSetMaxTokens          int
	hubSCIMSetTokenMaxExpiryDays int
	hubSCIMSetRateLimit          int

	hubSCIMTokenListIncludeRevoked bool
	hubSCIMTokenListLimit          int
	hubSCIMTokenListCursor         string

	hubSCIMTokenCreateName          string
	hubSCIMTokenCreateExpiresInDays int
	hubSCIMTokenCreateExpiresAt     string

	hubSCIMTokenDeleteForce bool
)

var hubSCIMCmd = &cobra.Command{
	Use:   "scim",
	Short: "Configure and manage SCIM 2.0 identity provisioning on the Hub",
	Long: `Configure SCIM 2.0 identity provisioning settings and manage SCIM bearer tokens.

Requires the hub.scim_provisioning experiment to be enabled on the Hub and
super-admin permissions (hub.scim.read / hub.scim.update). Mutations require
an interactive super-admin session ('scion hub auth login').`,
}

var hubSCIMConfigCmd = &cobra.Command{
	Use:   "config",
	Short: "Inspect or update SCIM 2.0 provisioning configuration",
	Long: `Inspect or update SCIM 2.0 provisioning configuration on the Hub.

Running 'scion hub scim config' with no subcommand displays the current
configuration (equivalent to 'scion hub scim config show').`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, endpoint, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubSCIMConfigShow(ctx, svc, endpoint, cmd.OutOrStdout())
	},
}

var hubSCIMConfigShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Display the Hub's SCIM 2.0 provisioning configuration",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, endpoint, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubSCIMConfigShow(ctx, svc, endpoint, cmd.OutOrStdout())
	},
}

var hubSCIMConfigSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Update the Hub's SCIM 2.0 provisioning configuration",
	Long: `Partially update the Hub's SCIM 2.0 provisioning configuration.

Only fields explicitly passed as flags are sent to the Hub. At least one
setting flag must be specified.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		req, err := buildHubSCIMConfigSetRequest(cmd)
		if err != nil {
			return err
		}
		svc, endpoint, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubSCIMConfigSet(ctx, svc, endpoint, req, cmd.OutOrStdout())
	},
}

var hubSCIMTokensCmd = &cobra.Command{
	Use:     "tokens",
	Aliases: []string{"token"},
	Short:   "Manage SCIM 2.0 bearer tokens",
	Long: `List, create, revoke, and delete SCIM 2.0 bearer tokens used by identity
providers to authenticate to the Hub's /scim/v2 endpoints.`,
}

var hubSCIMTokensListCmd = &cobra.Command{
	Use:   "list",
	Short: "List SCIM 2.0 bearer tokens",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if hubSCIMTokenListLimit < 1 {
			return newUsageError("--limit must be a positive integer")
		}
		svc, _, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		opts := &hubclient.ListSCIMTokensOptions{
			IncludeRevoked: hubSCIMTokenListIncludeRevoked,
			Limit:          hubSCIMTokenListLimit,
			Cursor:         hubSCIMTokenListCursor,
		}
		return runHubSCIMTokensList(ctx, svc, opts, time.Now(), cmd.OutOrStdout())
	},
}

var hubSCIMTokensCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new SCIM 2.0 bearer token",
	Long: `Create a new SCIM 2.0 bearer token for an identity provider integration.

The raw bearer token value is printed once to stdout and cannot be retrieved
later. Store it securely in your identity provider.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		req, err := buildHubSCIMTokenCreateRequest(cmd)
		if err != nil {
			return err
		}
		svc, _, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubSCIMTokensCreate(ctx, svc, req, cmd.OutOrStdout())
	},
}

var hubSCIMTokensRevokeCmd = &cobra.Command{
	Use:   "revoke <id>",
	Short: "Revoke a SCIM 2.0 bearer token",
	Long: `Revoke a SCIM 2.0 bearer token. The token is immediately rejected by
/scim/v2 endpoints while remaining visible in listings with --include-revoked.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, _, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubSCIMTokensRevoke(ctx, svc, args[0], cmd.OutOrStdout())
	},
}

var hubSCIMTokensDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Permanently delete a SCIM 2.0 bearer token",
	Long: `Permanently delete a SCIM 2.0 bearer token. This cannot be undone.

Prompts for confirmation unless --yes/-y or --force is passed.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		confirm := scimDeleteConfirm{
			Yes:            autoConfirm,
			Force:          hubSCIMTokenDeleteForce,
			NonInteractive: nonInteractive,
			Interactive:    isInteractiveTerminal(),
			Ask:            func(prompt string) bool { return hubsync.ConfirmAction(prompt, false, false) },
		}
		if err := confirmSCIMTokenDelete(args[0], confirm); err != nil {
			return err
		}
		confirm.Yes = true
		svc, _, ctx, cancel, err := hubSCIMClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubSCIMTokensDelete(ctx, svc, args[0], confirm, cmd.OutOrStdout())
	},
}

func init() {
	hubCmd.AddCommand(hubSCIMCmd)

	hubSCIMCmd.AddCommand(hubSCIMConfigCmd)
	hubSCIMConfigCmd.AddCommand(hubSCIMConfigShowCmd)
	hubSCIMConfigCmd.AddCommand(hubSCIMConfigSetCmd)

	hubSCIMCmd.AddCommand(hubSCIMTokensCmd)
	hubSCIMTokensCmd.AddCommand(hubSCIMTokensListCmd)
	hubSCIMTokensCmd.AddCommand(hubSCIMTokensCreateCmd)
	hubSCIMTokensCmd.AddCommand(hubSCIMTokensRevokeCmd)
	hubSCIMTokensCmd.AddCommand(hubSCIMTokensDeleteCmd)

	rejectUnknownSubcommands(hubSCIMCmd)
	rejectUnknownSubcommands(hubSCIMTokensCmd)

	registerHubSCIMConfigSetFlags(hubSCIMConfigSetCmd)
	registerHubSCIMTokensListFlags(hubSCIMTokensListCmd)
	registerHubSCIMTokensCreateFlags(hubSCIMTokensCreateCmd)
	hubSCIMTokensDeleteCmd.Flags().BoolVar(&hubSCIMTokenDeleteForce, "force", false, "Skip confirmation prompt")
}

func registerHubSCIMConfigSetFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.BoolVar(&hubSCIMSetEnabled, "enabled", false, "Enable or disable SCIM 2.0 provisioning")
	f.StringVar(&hubSCIMSetDeleteMode, "delete-mode", "", "User deletion mode: deactivate or safe_delete")
	f.IntVar(&hubSCIMSetMaxTokens, "max-tokens", 0, "Maximum number of active SCIM bearer tokens")
	f.IntVar(&hubSCIMSetTokenMaxExpiryDays, "token-max-expiry-days", 0, "Maximum SCIM bearer token lifetime in days")
	f.IntVar(&hubSCIMSetRateLimit, "rate-limit", 0, "SCIM endpoint rate limit (requests per minute)")
}

func registerHubSCIMTokensListFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.BoolVar(&hubSCIMTokenListIncludeRevoked, "include-revoked", false, "Include revoked tokens in the listing")
	f.IntVar(&hubSCIMTokenListLimit, "limit", scimDefaultTokenListLimit, "Maximum number of tokens to return per page")
	f.StringVar(&hubSCIMTokenListCursor, "cursor", "", "Pagination cursor from a previous listing")
}

func registerHubSCIMTokensCreateFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&hubSCIMTokenCreateName, "name", "", "Descriptive name for the SCIM bearer token (required)")
	f.IntVar(&hubSCIMTokenCreateExpiresInDays, "expires-in-days", 0, "Token lifetime in days (mutually exclusive with --expires-at)")
	f.StringVar(&hubSCIMTokenCreateExpiresAt, "expires-at", "", "Explicit token expiry as an RFC3339 timestamp (mutually exclusive with --expires-in-days)")
	_ = cmd.MarkFlagRequired("name")
}

func scimOutputFormat() (string, error) {
	if outputFormat == "" && outputJSONFlag {
		return "json", nil
	}
	return settingsOutputFormat()
}

func hubSCIMClient(cmd *cobra.Command) (hubclient.SCIMService, string, context.Context, context.CancelFunc, error) {
	if _, err := scimOutputFormat(); err != nil {
		return nil, "", nil, nil, err
	}
	_, client, err := loadHubClient()
	if err != nil {
		return nil, "", nil, nil, err
	}
	parentCtx := cmd.Context()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 60*time.Second)
	return client.SCIM(), invocationHubEndpoint(), ctx, cancel, nil
}

func scimBaseURL(hubEndpoint string) string {
	ep := strings.TrimRight(strings.TrimSpace(hubEndpoint), "/")
	if ep == "" {
		return "-"
	}
	return ep + "/scim/v2"
}

func printSCIMConfig(out io.Writer, cfg *hubclient.SCIMConfig, hubEndpoint string) {
	_, _ = fmt.Fprintf(out, "Enabled:                 %v\n", cfg.Enabled)
	_, _ = fmt.Fprintf(out, "Delete Mode:             %s\n", orDash(cfg.DeleteMode))
	_, _ = fmt.Fprintf(out, "Max Tokens:              %d\n", cfg.MaxTokens)
	_, _ = fmt.Fprintf(out, "Token Max Expiry (days): %d\n", cfg.TokenMaxExpiryDays)
	_, _ = fmt.Fprintf(out, "Rate Limit (req/min):    %d\n", cfg.RateLimitPerMinute)
	_, _ = fmt.Fprintf(out, "SCIM Base URL:           %s\n", scimBaseURL(hubEndpoint))
}

func runHubSCIMConfigShow(ctx context.Context, svc hubclient.SCIMService, hubEndpoint string, out io.Writer) error {
	format, err := scimOutputFormat()
	if err != nil {
		return err
	}
	cfg, err := svc.GetConfig(ctx)
	if err != nil {
		return formatSCIMError(err)
	}
	if format != "" {
		return writeStructured(out, format, cfg)
	}
	printSCIMConfig(out, cfg, hubEndpoint)
	return nil
}

func buildHubSCIMConfigSetRequest(cmd *cobra.Command) (*hubclient.UpdateSCIMConfigRequest, error) {
	f := cmd.Flags()
	req := &hubclient.UpdateSCIMConfigRequest{}
	anySet := false

	if f.Changed("enabled") {
		v, err := f.GetBool("enabled")
		if err != nil {
			return nil, err
		}
		req.Enabled = &v
		anySet = true
	}
	if f.Changed("delete-mode") {
		v, err := f.GetString("delete-mode")
		if err != nil {
			return nil, err
		}
		if v != scimDeleteModeDeactivate && v != scimDeleteModeSafeDelete {
			return nil, newUsageError("invalid --delete-mode %q: must be %q or %q", v, scimDeleteModeDeactivate, scimDeleteModeSafeDelete)
		}
		req.DeleteMode = &v
		anySet = true
	}
	if f.Changed("max-tokens") {
		v, err := f.GetInt("max-tokens")
		if err != nil {
			return nil, err
		}
		req.MaxTokens = &v
		anySet = true
	}
	if f.Changed("token-max-expiry-days") {
		v, err := f.GetInt("token-max-expiry-days")
		if err != nil {
			return nil, err
		}
		req.TokenMaxExpiryDays = &v
		anySet = true
	}
	if f.Changed("rate-limit") {
		v, err := f.GetInt("rate-limit")
		if err != nil {
			return nil, err
		}
		req.RateLimitPerMinute = &v
		anySet = true
	}

	if !anySet {
		return nil, newUsageError("at least one setting flag must be specified (--enabled, --delete-mode, --max-tokens, --token-max-expiry-days, or --rate-limit)")
	}
	return req, nil
}

func runHubSCIMConfigSet(ctx context.Context, svc hubclient.SCIMService, hubEndpoint string, req *hubclient.UpdateSCIMConfigRequest, out io.Writer) error {
	format, err := scimOutputFormat()
	if err != nil {
		return err
	}
	cfg, err := svc.UpdateConfig(ctx, req)
	if err != nil {
		return formatSCIMError(err)
	}
	if format != "" {
		return writeStructured(out, format, cfg)
	}
	printSCIMConfig(out, cfg, hubEndpoint)
	return nil
}

func runHubSCIMTokensList(ctx context.Context, svc hubclient.SCIMService, opts *hubclient.ListSCIMTokensOptions, now time.Time, out io.Writer) error {
	format, err := scimOutputFormat()
	if err != nil {
		return err
	}
	resp, err := svc.ListTokens(ctx, opts)
	if err != nil {
		return formatSCIMError(err)
	}
	if format != "" {
		return writeStructured(out, format, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(out, "No SCIM bearer tokens found.")
		return nil
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tPREFIX\tSTATUS\tCREATED\tEXPIRES\tLAST USED\tCREATED BY")
	for _, tok := range resp.Items {
		status := "active"
		if tok.Revoked {
			status = "revoked"
		} else if tok.ExpiresAt != nil && tok.ExpiresAt.Before(now) {
			status = "expired"
		}

		expires := "-"
		if tok.ExpiresAt != nil {
			expires = clitime.Format(*tok.ExpiresAt, clitime.Full)
		}
		lastUsed := "never"
		if tok.LastUsed != nil {
			lastUsed = clitime.Format(*tok.LastUsed, clitime.Full)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			tok.ID,
			tok.Name,
			tok.Prefix,
			status,
			clitime.Format(tok.Created, clitime.Full),
			expires,
			lastUsed,
			orDash(tok.CreatedBy),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if resp.NextCursor != "" {
		_, _ = fmt.Fprintf(out, "\nMore tokens available. Next page: --cursor %s\n", resp.NextCursor)
	}
	return nil
}

func buildHubSCIMTokenCreateRequest(cmd *cobra.Command) (*hubclient.CreateSCIMTokenRequest, error) {
	f := cmd.Flags()
	name, err := f.GetString("name")
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, newUsageError("--name is required")
	}

	hasDays := f.Changed("expires-in-days")
	hasAt := f.Changed("expires-at")
	if hasDays && hasAt {
		return nil, newUsageError("--expires-in-days and --expires-at are mutually exclusive")
	}

	req := &hubclient.CreateSCIMTokenRequest{Name: name}
	if hasDays {
		days, err := f.GetInt("expires-in-days")
		if err != nil {
			return nil, err
		}
		if days < 1 {
			return nil, newUsageError("--expires-in-days must be a positive integer")
		}
		req.ExpiresInDays = &days
	}
	if hasAt {
		raw, err := f.GetString("expires-at")
		if err != nil {
			return nil, err
		}
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
		if err != nil {
			return nil, newUsageError("invalid --expires-at value %q: must be an RFC3339 timestamp (e.g. 2026-12-31T00:00:00Z)", raw)
		}
		req.ExpiresAt = &parsed
	}
	return req, nil
}

func runHubSCIMTokensCreate(ctx context.Context, svc hubclient.SCIMService, req *hubclient.CreateSCIMTokenRequest, out io.Writer) error {
	format, err := scimOutputFormat()
	if err != nil {
		return err
	}
	resp, err := svc.CreateToken(ctx, req)
	if err != nil {
		return formatSCIMError(err)
	}
	if format != "" {
		return writeStructured(out, format, resp)
	}

	_, _ = fmt.Fprintf(out, "Created SCIM bearer token: %s\n", resp.Name)
	_, _ = fmt.Fprintf(out, "  ID:      %s\n", resp.ID)
	_, _ = fmt.Fprintf(out, "  Prefix:  %s\n", resp.Prefix)
	if resp.ExpiresAt != nil {
		_, _ = fmt.Fprintf(out, "  Expires: %s\n", clitime.Format(*resp.ExpiresAt, clitime.Full))
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintf(out, "Token: %s\n", resp.Token)
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Save this token now; it will not be shown again.")
	return nil
}

func runHubSCIMTokensRevoke(ctx context.Context, svc hubclient.SCIMService, id string, out io.Writer) error {
	format, err := scimOutputFormat()
	if err != nil {
		return err
	}
	if err := svc.RevokeToken(ctx, id); err != nil {
		return formatSCIMTokenItemError(err)
	}
	if format != "" {
		return writeStructured(out, format, map[string]any{
			"revoked": true,
			"id":      id,
		})
	}
	_, _ = fmt.Fprintf(out, "Revoked SCIM bearer token %s.\n", id)
	return nil
}

type scimDeleteConfirm struct {
	Yes            bool
	Force          bool
	NonInteractive bool
	Interactive    bool
	Ask            func(prompt string) bool
}

var errSCIMDeleteNeedsConfirmation = errors.New("not deleted: deleting a SCIM bearer token requires confirmation; pass --yes or --force")

func confirmSCIMTokenDelete(id string, confirm scimDeleteConfirm) error {
	if confirm.Yes || confirm.Force {
		return nil
	}
	if confirm.NonInteractive || !confirm.Interactive {
		return errSCIMDeleteNeedsConfirmation
	}
	if confirm.Ask == nil || !confirm.Ask(fmt.Sprintf("Permanently delete SCIM bearer token %s? This cannot be undone.", id)) {
		return errors.New("deletion cancelled")
	}
	return nil
}

func runHubSCIMTokensDelete(ctx context.Context, svc hubclient.SCIMService, id string, confirm scimDeleteConfirm, out io.Writer) error {
	format, err := scimOutputFormat()
	if err != nil {
		return err
	}
	if err := confirmSCIMTokenDelete(id, confirm); err != nil {
		return err
	}
	if err := svc.DeleteToken(ctx, id); err != nil {
		return formatSCIMTokenItemError(err)
	}
	if format != "" {
		return writeStructured(out, format, map[string]any{
			"deleted": true,
			"id":      id,
		})
	}
	_, _ = fmt.Fprintf(out, "Deleted SCIM bearer token %s.\n", id)
	return nil
}

// formatSCIMError wraps Hub API errors from SCIM admin collection/config
// endpoints with actionable operator guidance.
func formatSCIMError(err error) error {
	return formatSCIMErrorWithCollection(err, true)
}

func formatSCIMTokenItemError(err error) error {
	return formatSCIMErrorWithCollection(err, false)
}

func formatSCIMErrorWithCollection(err error, isCollection bool) error {
	if err == nil {
		return nil
	}
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return err
	}

	switch apiErr.StatusCode {
	case http.StatusForbidden:
		if cred, _ := apiErr.Details["credential"].(string); cred == "session_required" {
			return fmt.Errorf("%w\nHint: SCIM mutations require an interactive super-admin login via 'scion hub auth login' (SCION_HUB_TOKEN / user access tokens are not accepted)", err)
		}
		return fmt.Errorf("%w\nHint: SCIM administration requires super-admin permissions (hub.scim.read / hub.scim.update)", err)
	case http.StatusNotFound:
		if isCollection || !strings.Contains(strings.ToLower(apiErr.Message), "scim token") {
			return fmt.Errorf("%w\nHint: the hub.scim_provisioning experiment may be disabled on this Hub; enable it with 'scion hub experiments enable hub.scim_provisioning'", err)
		}
		return err
	case http.StatusConflict:
		if apiErr.Code == "revision_conflict" {
			return fmt.Errorf("%w\nHint: SCIM configuration was modified concurrently; refresh and re-run the command to retry", err)
		}
		return fmt.Errorf("%w\nHint: maximum active SCIM bearer token limit reached; revoke or delete an unused token, or raise --max-tokens", err)
	case http.StatusNotImplemented:
		return fmt.Errorf("%w\nHint: updating SCIM configuration requires DB-backed operational settings and is not supported in file-backed mode", err)
	default:
		return err
	}
}
