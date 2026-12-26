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
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
)

var (
	hubProfileIdentitiesLinkNoBrowser bool
	hubProfileIdentitiesNewPrimary    string

	// Test seams for browser opening and interactive confirmation.
	profileIdentitiesOpenBrowser = util.OpenBrowser
	profileIdentitiesConfirm     = func(prompt string) bool {
		return hubsync.ConfirmAction(prompt, false, false)
	}
	profileIdentitiesIsTerminal = util.IsTerminal
)

var errUnlinkNeedsConfirmation = errors.New("not unlinked: unlinking an identity needs confirmation, and stdin is not a terminal; " +
	"pass --yes (or --non-interactive, or the cli.interactive_disabled setting, which imply it) to confirm")

var hubProfileIdentitiesCmd = &cobra.Command{
	Use:   "identities",
	Short: "Manage linked external identities on your Scion profile",
	Long: `Inspect and manage linked Google identities on your Scion user profile.

These commands require the Hub's hub.multi_identity experiment to be enabled
and are available in human mode only.

Examples:
  scion hub profile identities list
  scion hub profile identities link
  scion hub profile identities set-primary alice@example.com
  scion hub profile identities unlink alice@gmail.com --yes`,
}

var hubProfileIdentitiesListCmd = &cobra.Command{
	Use:   "list",
	Short: "List linked identities on your profile",
	Long: `List the external identities linked to your Scion profile, including
which identity is primary and which authenticated the current session.

Examples:
  scion hub profile identities list
  scion hub profile identities list --json`,
	Args: cobra.NoArgs,
	RunE: runHubProfileIdentitiesList,
}

var hubProfileIdentitiesLinkCmd = &cobra.Command{
	Use:   "link",
	Short: "Link an additional Google identity via the Hub web UI",
	Long: `Open (or print) the Hub profile settings URL to link an additional
Google account to your Scion profile.

Identity linking requires an interactive web session with recent
re-authentication (step-up) plus a browser OAuth/OIDC round-trip so the Hub
can bind CSRF cookies and verify live control of the target Google account.

Examples:
  scion hub profile identities link
  scion hub profile identities link --no-browser
  scion hub profile identities link --json`,
	Args: cobra.NoArgs,
	RunE: runHubProfileIdentitiesLink,
}

var hubProfileIdentitiesSetPrimaryCmd = &cobra.Command{
	Use:   "set-primary <identity-id-or-email>",
	Short: "Set your profile's primary identity",
	Long: `Promote one of your linked Google identities to be your primary identity.

This atomically updates your profile email to match the chosen identity.
Requires an interactive session credential.

Examples:
  scion hub profile identities set-primary alice@example.com
  scion hub profile identities set-primary 550e8400-e29b-41d4-a716-446655440000`,
	Args: cobra.ExactArgs(1),
	RunE: runHubProfileIdentitiesSetPrimary,
}

var hubProfileIdentitiesUnlinkCmd = &cobra.Command{
	Use:   "unlink <identity-id-or-email>",
	Short: "Unlink an external identity from your profile",
	Long: `Unlink an external identity from your Scion profile.

At least one linked identity must remain on your profile. To unlink your
current primary identity, either promote another identity first with
'set-primary' or pass --new-primary <identity-id-or-email> to promote and
unlink atomically.

Sessions authenticated via the unlinked identity are invalidated immediately.
Requires confirmation unless --yes is passed.

Examples:
  scion hub profile identities unlink alice@gmail.com
  scion hub profile identities unlink alice@gmail.com --yes
  scion hub profile identities unlink alice@example.com --new-primary alice@gmail.com --yes`,
	Args: cobra.ExactArgs(1),
	RunE: runHubProfileIdentitiesUnlink,
}

func init() {
	hubProfileCmd.AddCommand(hubProfileIdentitiesCmd)
	hubProfileIdentitiesCmd.AddCommand(
		hubProfileIdentitiesListCmd,
		hubProfileIdentitiesLinkCmd,
		hubProfileIdentitiesSetPrimaryCmd,
		hubProfileIdentitiesUnlinkCmd,
	)

	hubProfileIdentitiesLinkCmd.Flags().BoolVar(&hubProfileIdentitiesLinkNoBrowser, "no-browser", false, "Print the linking URL without opening a browser")
	hubProfileIdentitiesUnlinkCmd.Flags().StringVar(&hubProfileIdentitiesNewPrimary, "new-primary", "", "Identity ID or email to promote to primary when unlinking the current primary identity")
}

func runHubProfileIdentitiesList(cmd *cobra.Command, _ []string) error {
	_, client, err := loadHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	return listMyIdentities(ctx, cmd.OutOrStdout(), client.Users(), isJSONOutput())
}

func listMyIdentities(ctx context.Context, out io.Writer, users hubclient.UserService, asJSON bool) error {
	resp, err := users.ListMyIdentities(ctx)
	if err != nil {
		return fmt.Errorf("failed to list linked identities: %w", err)
	}
	return writeIdentitiesList(out, resp, asJSON)
}

func writeIdentitiesList(out io.Writer, resp *hubclient.ListIdentitiesResponse, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	if resp == nil || len(resp.Identities) == 0 {
		_, _ = fmt.Fprintln(out, "No linked identities found.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tPROVIDER\tEMAIL\tDOMAIN\tPRIMARY\tSESSION\tLAST LOGIN")
	for _, id := range resp.Identities {
		primary := ""
		if id.IsPrimary {
			primary = "yes"
		}
		session := ""
		if id.IsCurrentSession {
			session = "current"
		}
		lastLogin := "-"
		if id.LastLoginAt != nil && !id.LastLoginAt.IsZero() {
			lastLogin = id.LastLoginAt.UTC().Format(time.RFC3339)
		}
		domain := id.HostedDomain
		if domain == "" {
			domain = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			id.ID, id.Provider, id.Email, domain, primary, session, lastLogin)
	}
	return tw.Flush()
}

func runHubProfileIdentitiesLink(cmd *cobra.Command, _ []string) error {
	hubURL, err := hubAuthURL("")
	if err != nil {
		return err
	}
	if hubURL == "" {
		return errHubNotConfigured
	}
	return linkProfileIdentity(cmd.OutOrStdout(), hubURL, hubProfileIdentitiesLinkNoBrowser, isJSONOutput())
}

func linkProfileIdentity(out io.Writer, hubURL string, noBrowser, asJSON bool) error {
	linkURL := strings.TrimRight(hubURL, "/") + "/profile/settings"
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]string{"url": linkURL})
	}
	if !noBrowser {
		if err := profileIdentitiesOpenBrowser(linkURL); err == nil {
			_, _ = fmt.Fprintf(out, "Opened %s in your browser.\n", linkURL)
			_, _ = fmt.Fprintln(out, "Complete Google identity linking under Profile Settings -> Linked Identities.")
			return nil
		}
	}
	_, _ = fmt.Fprintf(out, "Open this URL in your browser to link an additional Google identity:\n  %s\n", linkURL)
	_, _ = fmt.Fprintln(out, "Sign in with your current Scion profile and use Linked Identities -> Link Google Account.")
	return nil
}

func runHubProfileIdentitiesSetPrimary(cmd *cobra.Command, args []string) error {
	_, client, err := loadHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	return setMyPrimaryIdentity(ctx, cmd.OutOrStdout(), client.Users(), args[0], isJSONOutput())
}

func setMyPrimaryIdentity(ctx context.Context, out io.Writer, users hubclient.UserService, idOrEmail string, asJSON bool) error {
	identityID, err := resolveMyIdentityRef(ctx, users, idOrEmail)
	if err != nil {
		return err
	}
	updated, err := users.SetPrimaryIdentity(ctx, identityID)
	if err != nil {
		return fmt.Errorf("failed to set primary identity: %w", err)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(updated)
	}
	_, _ = fmt.Fprintf(out, "Primary identity set to %s (%s).\n", updated.Email, updated.ID)
	return nil
}

func runHubProfileIdentitiesUnlink(cmd *cobra.Command, args []string) error {
	_, client, err := loadHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	return unlinkMyIdentity(ctx, cmd.OutOrStdout(), client.Users(), args[0], hubProfileIdentitiesNewPrimary, autoConfirm, isJSONOutput())
}

func unlinkMyIdentity(ctx context.Context, out io.Writer, users hubclient.UserService, idOrEmail, newPrimaryRef string, yes, asJSON bool) error {
	identityID, err := resolveMyIdentityRef(ctx, users, idOrEmail)
	if err != nil {
		return err
	}
	var req *hubclient.UnlinkIdentityRequest
	if strings.TrimSpace(newPrimaryRef) != "" {
		newPrimaryID, err := resolveMyIdentityRef(ctx, users, newPrimaryRef)
		if err != nil {
			return fmt.Errorf("failed to resolve --new-primary %q: %w", newPrimaryRef, err)
		}
		req = &hubclient.UnlinkIdentityRequest{NewPrimaryIdentityID: newPrimaryID}
	}

	if !yes {
		if !profileIdentitiesIsTerminal() {
			return errUnlinkNeedsConfirmation
		}
		prompt := fmt.Sprintf("Unlink identity %s? Sessions authenticated via this identity will be invalidated immediately.", idOrEmail)
		if !profileIdentitiesConfirm(prompt) {
			_, _ = fmt.Fprintln(out, "Not unlinked.")
			return nil
		}
	}

	resp, err := users.UnlinkMyIdentity(ctx, identityID, req)
	if err != nil {
		return fmt.Errorf("failed to unlink identity: %w", err)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	_, _ = fmt.Fprintf(out, "Unlinked identity %s.\n", resp.UnlinkedIdentityID)
	if resp.NewPrimaryIdentityID != "" {
		_, _ = fmt.Fprintf(out, "New primary identity: %s\n", resp.NewPrimaryIdentityID)
	}
	if resp.RoleDemoted {
		_, _ = fmt.Fprintln(out, "Note: your Hub role was updated based on your remaining linked identities.")
	}
	if resp.CurrentSessionInvalidated {
		_, _ = fmt.Fprintln(out, "Note: your current session was invalidated; sign in again with a remaining identity.")
	}
	return nil
}

// resolveMyIdentityRef resolves an identity ID or email address against the
// caller's linked identities. Email lookups match case-insensitively; bare IDs
// that are not found locally are passed through so the Hub returns a standard
// 404 error.
func resolveMyIdentityRef(ctx context.Context, users hubclient.UserService, raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errors.New("identity ID or email is required")
	}
	if !strings.Contains(ref, "@") {
		return ref, nil
	}
	list, err := users.ListMyIdentities(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list linked identities to resolve %q: %w", ref, err)
	}
	var matches []hubclient.LinkedIdentity
	for _, item := range list.Identities {
		if strings.EqualFold(item.Email, ref) {
			matches = append(matches, item)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no linked identity found with email %q", ref)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("multiple linked identities match email %q; specify the identity ID instead", ref)
	}
	return matches[0].ID, nil
}
