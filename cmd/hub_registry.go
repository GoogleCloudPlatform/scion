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
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/spf13/cobra"
)

// The hub registry commands: 'scion hub add|list|rename|remove'. They manage
// the named hubs in ~/.scion/context.yaml. Logins stay in credentials.json,
// keyed by the hub's endpoint, so renaming a hub never touches them.

var (
	hubAddUse               bool
	hubAddTransport         string
	hubAddTransportSA       string
	hubAddTransportAudience string
	hubAddIAPMethod         string
	hubAddTokenCmd          string
	hubListCheck            bool
	hubRemoveLogout         bool
	hubRegistryForce        bool
)

// hubHealthTimeout bounds the health check of 'hub add' and 'hub list
// --check'.
var hubHealthTimeout = 5 * time.Second

var hubAddCmd = &cobra.Command{
	Use:   "add <name> <url>",
	Short: "Add a hub to the hub list",
	Long: `Add a hub to the hub list under a nickname.

The nickname uses lowercase letters, digits and '-' (at most 63 characters).
Each hub URL can be added once. After that, --hub <name> works anywhere a
hub URL is accepted, and 'scion use --hub <name>' makes it the current hub.

The hub's health is checked, but an unreachable hub is still added (with a
warning), so hubs can be added offline.

Example:
  scion hub add prod https://hub.example.com
  scion hub add prod https://hub.example.com --use
  scion hub add prod https://my-proxy-xyz.a.run.app --use --transport iap --transport-sa cli@my-proj.iam.gserviceaccount.com`,
	Args: cobra.ExactArgs(2),
	RunE: runHubAdd,
}

var hubListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the hubs in the hub list",
	Long: `List the hubs in the hub list, marking the current hub.

AUTH shows how the CLI would authenticate to each hub, from local state
only. The dev token belongs to the local workstation server, so it counts
only for a hub on a loopback address.

--check also checks whether each hub responds (REACHABLE) and whether it
accepts the CLI's credential for it (VERIFIED: yes, no, or - when it was
not checked). Each hub is sent only its own credential (its login, or the
dev token for a loopback hub) and only the transport auth of its own entry.
Tokens from the environment are never sent.`,
	Args: cobra.NoArgs,
	RunE: runHubList,
}

var hubRenameCmd = &cobra.Command{
	Use:   "rename <old> <new>",
	Short: "Rename a hub in the hub list",
	Long: `Rename a hub in the hub list. The current hub and the projects known on
that hub follow the new name. Logins are unaffected.`,
	Args: cobra.ExactArgs(2),
	RunE: runHubRename,
}

var hubRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a hub from the hub list",
	Long: `Remove a hub from the hub list, together with the projects known on it.
If it was the current hub, no hub is current afterwards.

The stored login for the hub is kept, so the hub can be added again
without logging in; --logout removes it too.`,
	Args: cobra.ExactArgs(1),
	RunE: runHubRemove,
}

func init() {
	hubAddCmd.Flags().BoolVar(&hubAddUse, "use", false, "Also make the hub the current hub")
	hubAddCmd.Flags().StringVar(&hubAddTransport, "transport", "", `Transport auth mode: "iap" or "cloudrun_invoker"`)
	hubAddCmd.Flags().StringVar(&hubAddTransportSA, "transport-sa", "", "Service account email for IAM Credentials transport auth (signJwt or generateIdToken)")
	hubAddCmd.Flags().StringVar(&hubAddTransportAudience, "transport-audience", "", "OIDC/JWT audience for transport auth (defaults to hub URL for IAP signjwt)")
	hubAddCmd.Flags().StringVar(&hubAddIAPMethod, "iap-method", "", `IAP token method: "signjwt" (Cloud Run Direct IAP) or "idtoken" (Load Balancer / custom OAuth IAP); auto-inferred when omitted`)
	hubAddCmd.Flags().StringVar(&hubAddTokenCmd, "token-cmd", "", "Credential helper command (executed directly without a shell) returning the transport token on stdout")
	hubListCmd.Flags().BoolVar(&hubListCheck, "check", false, "Check whether each hub responds and accepts the CLI's credential")
	hubRemoveCmd.Flags().BoolVar(&hubRemoveLogout, "logout", false, "Also remove the stored login for the hub")
	for _, c := range []*cobra.Command{hubAddCmd, hubRenameCmd, hubRemoveCmd} {
		c.Flags().BoolVar(&hubRegistryForce, "force", false, "Replace an unreadable ~/.scion/context.yaml")
	}
	hubCmd.AddCommand(hubAddCmd, hubListCmd, hubRenameCmd, hubRemoveCmd)
}

// checkHubRegistryAvailable refuses the hub registry commands inside an
// agent, which never reads or writes the user's hub list.
func checkHubRegistryAvailable() error {
	if contextDisabled(resolveMode()) {
		return errors.New("the hub list is not available inside an agent")
	}
	return nil
}

// updateHubRegistry writes context.yaml for the hub registry commands,
// replacing an unreadable file only with --force.
func updateHubRegistry(fn func(*config.CLIContext) error) error {
	update := config.UpdateCLIContext
	if hubRegistryForce {
		update = config.UpdateCLIContextForce
	}
	err := update(fn)
	if errors.Is(err, config.ErrCLIContextCorrupt) {
		return fmt.Errorf("%w\n\nFix or remove the file, or rerun with --force to replace it", err)
	}
	return err
}

// hubResponds checks the health of the hub at endpoint within
// hubHealthTimeout. It sends no user credential. With fanOut (a check of
// hubs the user did not name, such as 'hub list --check'), only the
// transport of the hub's own entry applies, never the environment's (see
// fanOutTransport).
var hubResponds = func(endpoint string, fanOut bool) error {
	opts := []hubclient.Option{hubclient.WithTimeout(hubHealthTimeout)}
	if fanOut {
		src, mode, err := fanOutTransport(endpoint)
		if err != nil {
			return err
		}
		opts = append(opts, hubclient.WithTransportAuth(src, mode))
	} else {
		if err := checkUserHubTransport(endpoint); err != nil {
			return err
		}
		src, mode, err := resolveEffectiveHubTransport(endpoint)
		if err != nil {
			return err
		}
		if src != nil {
			opts = append(opts, hubclient.WithTransportAuth(src, mode))
		}
	}
	client, err := newUserHubClient(endpoint, opts...)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), hubHealthTimeout)
	defer cancel()
	_, err = client.Health(ctx)
	return hubclient.HintProxyError(err)
}

// printUnreachableHub prints the warning for a hub at endpoint that did not
// respond to the health check of 'hub add' or 'config set hub.endpoint'.
func printUnreachableHub(stderr io.Writer, endpoint string, err error) {
	if errors.Is(err, config.ErrPlaintextNonLoopback) {
		// Nothing was sent: the hub was not asked, and every command that
		// sends a credential to it will refuse it the same way.
		_, _ = fmt.Fprintf(stderr, "Warning: the hub at %s was not checked, and commands that send credentials to it will refuse it: %v\n", config.RedactURL(endpoint), err)
		return
	}
	_, _ = fmt.Fprintf(stderr, "Warning: the hub at %s did not respond: %v\n", endpoint, err)
}

// hubAuthLabel is the AUTH column of 'hub list' for info, one of the four
// labels: "oauth (<user>)", "dev", "env token" or "none". A token that is
// not a login (SCION_HUB_TOKEN, SCION_AUTH_TOKEN or the agent token file)
// is "env token"; transport-only proxy auth carries no CLI credential and
// is "none".
func hubAuthLabel(info authInfo) string {
	switch {
	case info.MethodType == "oauth":
		if u := useAuthUser(info); u != "" {
			return "oauth (" + u + ")"
		}
		return "oauth"
	case info.IsDevAuth:
		return "dev"
	case info.MethodType == "bearer", info.MethodType == "agent_token":
		return "env token"
	}
	return "none"
}

// hubAuthFor computes, from local state only, how the CLI authenticates to
// endpoint, with the dev token counting only for a loopback hub (see
// scopeDevAuth).
func hubAuthFor(endpoint string) authInfo {
	return scopeDevAuth(getAuthInfo(&config.Settings{}, endpoint), endpoint)
}

// hubAuthToken returns the credential 'hub list --check' sends to the hub at
// endpoint to verify info: the hub's own login, or the dev token for a
// loopback hub. Any other token is not tied to a hub and is never sent, so
// then it returns "".
func hubAuthToken(endpoint string, info authInfo) string {
	switch {
	case info.MethodType == "oauth" && info.OAuthCreds != nil:
		return info.OAuthCreds.AccessToken
	case info.MethodType == "devauth" && isLocalhostEndpoint(endpoint):
		return apiclient.ResolveDevToken()
	}
	return ""
}

// hubAccepts asks the hub at endpoint, with an authenticated identity call
// within hubHealthTimeout, whether it accepts token. Like hubResponds, with
// fanOut only the transport of the hub's own entry applies (see
// fanOutTransport). ok reports whether the hub answered: a hub that rejects
// the token (401) answers with accepted false, while any other failure is
// not an answer.
var hubAccepts = func(endpoint, token string, fanOut bool) (accepted, ok bool) {
	opts := []hubclient.Option{hubclient.WithTimeout(hubHealthTimeout), hubclient.WithBearerToken(token)}
	if fanOut {
		src, mode, err := fanOutTransport(endpoint)
		if err != nil {
			return false, false
		}
		opts = append(opts, hubclient.WithTransportAuth(src, mode))
	} else {
		if err := checkUserHubTransport(endpoint); err != nil {
			return false, false
		}
		src, mode, err := resolveEffectiveHubTransport(endpoint)
		if err != nil {
			return false, false
		}
		if src != nil {
			opts = append(opts, hubclient.WithTransportAuth(src, mode))
		}
	}
	client, err := newUserHubClient(endpoint, opts...)
	if err != nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), hubHealthTimeout)
	defer cancel()
	_, err = client.Auth().Me(ctx)
	switch {
	case err == nil:
		return true, true
	case apiclient.IsUnauthorizedError(err):
		return false, true
	}
	return false, false
}

// hubAddJSON is the JSON result of 'hub add'.
type hubAddJSON struct {
	Name      string `json:"name"`
	Endpoint  string `json:"endpoint"`
	Current   bool   `json:"current"`
	Reachable bool   `json:"reachable"`
	Auth      string `json:"auth"`
}

func buildHubAddTransport(mode, sa, audience, iapMethod, tokenCmd string) (*config.HubTransportConfig, error) {
	mode = strings.TrimSpace(mode)
	sa = strings.TrimSpace(sa)
	audience = strings.TrimSpace(audience)
	iapMethod = strings.TrimSpace(iapMethod)
	tokenCmd = strings.TrimSpace(tokenCmd)

	if mode == "" && sa == "" && audience == "" && iapMethod == "" && tokenCmd == "" {
		return nil, nil
	}
	if mode == "" {
		mode = "iap"
	}
	if mode != "iap" && mode != "cloudrun_invoker" {
		return nil, fmt.Errorf("invalid --transport %q: must be \"iap\" or \"cloudrun_invoker\"", mode)
	}
	if tokenCmd != "" {
		if _, err := transportauth.ParseCommandArgs(tokenCmd); err != nil {
			return nil, fmt.Errorf("invalid --token-cmd: %w", err)
		}
		if sa != "" || iapMethod != "" || audience != "" {
			return nil, errors.New("--token-cmd cannot be combined with --transport-sa, --iap-method, or --transport-audience")
		}
		return &config.HubTransportConfig{Mode: mode, TransportCommand: tokenCmd}, nil
	}
	if audience != "" {
		if err := transportauth.ValidateTokenAudience(audience); err != nil {
			return nil, fmt.Errorf("invalid --transport-audience: %w", err)
		}
	}
	if iapMethod != "" {
		resolved, err := transportauth.ResolveIAPMethod(mode, iapMethod, audience)
		if err != nil {
			return nil, err
		}
		iapMethod = resolved
	}
	if sa != "" {
		if err := transportauth.ValidateTargetServiceAccount(sa); err != nil {
			return nil, fmt.Errorf("invalid --transport-sa %q: must be a service account email", sa)
		}
		resolved, err := transportauth.ResolveIAPMethod(mode, iapMethod, audience)
		if err != nil {
			return nil, err
		}
		if resolved == transportauth.IAPMethodIDToken && audience == "" {
			return nil, errors.New("transport idtoken requires --transport-audience (OAuth client ID)")
		}
	}
	return &config.HubTransportConfig{
		Mode:           mode,
		Audience:       audience,
		ServiceAccount: sa,
		IAPMethod:      iapMethod,
	}, nil
}

func runHubAdd(cmd *cobra.Command, args []string) error {
	if err := checkHubRegistryAvailable(); err != nil {
		return err
	}
	transportCfg, err := buildHubAddTransport(hubAddTransport, hubAddTransportSA, hubAddTransportAudience, hubAddIAPMethod, hubAddTokenCmd)
	if err != nil {
		return asUsageError(err)
	}
	return hubAdd(cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], args[1], hubAddUse, transportCfg)
}

func hubAdd(out, stderr io.Writer, name, url string, use bool, transportCfg *config.HubTransportConfig) error {
	var endpoint string
	var current bool
	err := updateHubRegistry(func(c *config.CLIContext) error {
		if err := c.AddHub(name, url); err != nil {
			return err
		}
		if transportCfg.HasConfig() {
			t := *transportCfg
			c.Hubs[name].Transport = &t
		}
		endpoint = c.Hubs[name].Endpoint
		if use {
			c.CurrentHub = name
		}
		current = c.CurrentHub == name
		return nil
	})
	if err != nil {
		return err
	}

	// The hub the user named: as before, transport auth from the
	// environment applies.
	healthErr := hubResponds(endpoint, false)
	info := hubAuthFor(endpoint)
	if isJSONOutput() {
		return outputJSON(hubAddJSON{
			Name: name, Endpoint: endpoint, Current: current,
			Reachable: healthErr == nil, Auth: info.MethodType,
		})
	}
	_, _ = fmt.Fprintf(out, "Added hub '%s' (%s).\n", name, endpoint)
	if use {
		_, _ = fmt.Fprintf(out, "Now using hub '%s'.\n", name)
	}
	if healthErr != nil {
		printUnreachableHub(stderr, endpoint, healthErr)
	}
	if info.MethodType == "none" {
		_, _ = fmt.Fprintf(out, "Not logged in to hub '%s'. Run: scion hub auth login --hub %s\n", name, name)
	}
	return nil
}

// hubListJSON is one entry of the JSON result of 'hub list'.
type hubListJSON struct {
	Current   bool        `json:"current"`
	Name      string      `json:"name"`
	Endpoint  string      `json:"endpoint"`
	Auth      useAuthJSON `json:"auth"`
	Reachable *bool       `json:"reachable,omitempty"`
	// Verified is whether the hub accepted the CLI's credential; it is
	// omitted when that was not checked.
	Verified *bool `json:"verified,omitempty"`
}

func runHubList(cmd *cobra.Command, args []string) error {
	if err := checkHubRegistryAvailable(); err != nil {
		return err
	}
	return hubList(cmd.OutOrStdout(), cmd.ErrOrStderr(), hubListCheck)
}

func hubList(out, stderr io.Writer, check bool) error {
	c := loadUseContext(stderr)
	names := c.HubNames()
	// How the CLI authenticates to each hub, computed once from local state
	// and used for the check, the AUTH column and the JSON.
	infos := make([]authInfo, len(names))
	for i, name := range names {
		infos[i] = hubAuthFor(c.Hubs[name].Endpoint)
	}

	var reachable []bool
	// refused marks a hub the transport rule refused: it was not asked.
	var refused []bool
	var verified []*bool
	if check {
		reachable = make([]bool, len(names))
		refused = make([]bool, len(names))
		verified = make([]*bool, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			endpoint := c.Hubs[name].Endpoint
			// Every hub but the effective one is checked with only its
			// own entry's transport.
			fanOut := !hubGetsFullChain(endpoint, false)
			wg.Add(1)
			go func(i int, endpoint string, fanOut bool) {
				defer wg.Done()
				err := hubResponds(endpoint, fanOut)
				reachable[i] = err == nil
				refused[i] = errors.Is(err, config.ErrPlaintextNonLoopback)
				if !reachable[i] {
					return
				}
				token := hubAuthToken(endpoint, infos[i])
				if token == "" {
					return
				}
				if accepted, ok := hubAccepts(endpoint, token, fanOut); ok {
					verified[i] = &accepted
				}
			}(i, endpoint, fanOut)
		}
		wg.Wait()
	}

	rows := make([]hubListJSON, 0, len(names))
	for i, name := range names {
		h := c.Hubs[name]
		info := infos[i]
		row := hubListJSON{
			Current:  name == c.CurrentHub,
			Name:     name,
			Endpoint: config.RedactURL(h.Endpoint),
			Auth:     useAuthJSON{Method: info.MethodType, User: useAuthUser(info)},
		}
		if check {
			r := reachable[i]
			row.Reachable = &r
			row.Verified = verified[i]
		}
		rows = append(rows, row)
	}
	if isJSONOutput() {
		return outputJSON(rows)
	}
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "No hubs registered. Add one with 'scion hub add <name> <url>'.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	header := "CURRENT\tNAME\tENDPOINT\tAUTH"
	if check {
		header += "\tREACHABLE\tVERIFIED"
	}
	_, _ = fmt.Fprintln(w, header)
	for i, row := range rows {
		mark := ""
		if row.Current {
			mark = "*"
		}
		line := fmt.Sprintf("%s\t%s\t%s\t%s", mark, row.Name, row.Endpoint, hubAuthLabel(infos[i]))
		if check {
			reach := yesNo(*row.Reachable)
			if refused[i] {
				reach = "refused (plain http)"
			}
			line += "\t" + reach + "\t" + verifiedLabel(row.Verified)
		}
		_, _ = fmt.Fprintln(w, line)
	}
	return w.Flush()
}

// verifiedLabel is the VERIFIED column of 'hub list --check': "yes" or "no"
// when the hub answered, "-" when the credential was not checked.
func verifiedLabel(v *bool) string {
	if v == nil {
		return "-"
	}
	return yesNo(*v)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func runHubRename(cmd *cobra.Command, args []string) error {
	if err := checkHubRegistryAvailable(); err != nil {
		return err
	}
	return hubRename(cmd.OutOrStdout(), args[0], args[1])
}

func hubRename(out io.Writer, oldName, newName string) error {
	err := updateHubRegistry(func(c *config.CLIContext) error {
		if c.Hubs[oldName] == nil {
			return unknownHubError(oldName, c)
		}
		return c.RenameHub(oldName, newName)
	})
	if err != nil {
		return err
	}
	if isJSONOutput() {
		return outputJSON(map[string]string{"old": oldName, "new": newName})
	}
	_, _ = fmt.Fprintf(out, "Renamed hub '%s' to '%s'.\n", oldName, newName)
	return nil
}

// hubRemoveJSON is the JSON result of 'hub remove'.
type hubRemoveJSON struct {
	Name       string `json:"name"`
	Endpoint   string `json:"endpoint"`
	WasCurrent bool   `json:"was_current"`
	LoggedOut  bool   `json:"logged_out"`
}

func runHubRemove(cmd *cobra.Command, args []string) error {
	if err := checkHubRegistryAvailable(); err != nil {
		return err
	}
	return hubRemove(cmd.OutOrStdout(), args[0], hubRemoveLogout)
}

func hubRemove(out io.Writer, name string, logout bool) error {
	var removed *config.HubEntry
	var wasCurrent bool
	err := updateHubRegistry(func(c *config.CLIContext) error {
		if c.Hubs[name] == nil {
			return unknownHubError(name, c)
		}
		var err error
		removed, wasCurrent, err = c.RemoveHub(name)
		return err
	})
	if err != nil {
		return err
	}
	if logout {
		if err := credentials.Remove(removed.Endpoint); err != nil {
			return fmt.Errorf("removed hub '%s', but could not remove its login: %w", name, err)
		}
	}
	if isJSONOutput() {
		return outputJSON(hubRemoveJSON{Name: name, Endpoint: removed.Endpoint, WasCurrent: wasCurrent, LoggedOut: logout})
	}
	_, _ = fmt.Fprintf(out, "Removed hub '%s' (%s).\n", name, removed.Endpoint)
	if wasCurrent {
		_, _ = fmt.Fprintln(out, "It was the current hub; pick another with 'scion use --hub <name>' ('scion hub list' shows them).")
	}
	switch {
	case logout:
		_, _ = fmt.Fprintf(out, "Removed the stored login for %s.\n", removed.Endpoint)
	case credentials.IsAuthenticated(removed.Endpoint):
		_, _ = fmt.Fprintf(out, "Note: the stored login for %s was kept, so adding the hub again needs no login; 'scion hub auth logout --hub %s' removes it.\n", removed.Endpoint, removed.Endpoint)
	}
	return nil
}
