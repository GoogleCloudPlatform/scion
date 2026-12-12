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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	hubProjectsLimit = 500
	hubProjectsAll   bool
	hubBrokersLimit  = 50
	hubBrokersAll    bool
)

// hubCmd represents the hub command
var hubCmd = &cobra.Command{
	Use:   "hub",
	Short: "Interact with the Scion Hub",
	Long: `Commands for interacting with a remote Scion Hub.

The Hub provides centralized coordination for projects, agents, and templates
across multiple runtime brokers.

The Hub is taken from, in order:
  - the --hub flag on any command (a hub nickname or URL)
  - the SCION_HUB_ENDPOINT environment variable
  - the hub a linked project directory was linked to ('scion hub link')
  - the current hub ('scion use --hub <name>')
Add a hub with 'scion hub add <name> <url>', or start a local one with
'scion server start'.`,
	// Args/Run make this command Runnable so cobra validates subcommand
	// names: an unrecognized subcommand (e.g. a removed alias) returns an
	// "unknown command" error instead of silently falling through to this
	// command's own help with exit status 0.
	//
	// A bare "hub" (no subcommand), and "hub help ..." (cobra only
	// registers a real "help" subcommand on the root command, so under
	// "hub" it would otherwise hit the same unknown-command path) return
	// pflag.ErrHelp instead of going through cobra.NoArgs. Cobra's
	// ExecuteC handles ErrHelp specially: it prints help and returns a nil
	// error *before* any PersistentPreRunE hook runs. That distinction
	// matters here because root's PersistentPreRunE requires an active
	// scion project for "hub" (it's not in the exempt command list), so
	// letting a bare "hub" fall through to a normal nil return would turn
	// "scion hub" run outside a project into a "not in a scion project"
	// error instead of printing help.
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 || args[0] == "help" {
			return pflag.ErrHelp
		}
		return cobra.NoArgs(cmd, args)
	},
	// Must be Runnable (any Run/RunE) for the Args validator above to be
	// evaluated at all; the actual printing happens via the ErrHelp path.
	Run: func(cmd *cobra.Command, args []string) {},
}

// hubStatusCmd shows Hub connection status
var hubStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show Hub connection status",
	Long:  `Show the current Hub connection status and configuration.`,
	RunE:  runHubStatus,
}

// hubProjectsCmd lists projects on the Hub
var hubProjectsCmd = &cobra.Command{
	Use:     "projects [project-name-or-id]",
	Aliases: []string{"project"},
	Short:   "List projects on the Hub",
	Long: `List projects registered on the Hub that you have access to.

If a project name or ID is provided, shows detailed information for that
project.

Examples:
  # List all projects
  scion hub projects

  # Show info for a specific project
  scion hub project my-project`,
	Args: cobra.MaximumNArgs(1),
	RunE: runHubProjects,
}

// hubProjectsInfoCmd shows detailed information about a project
var hubProjectsInfoCmd = &cobra.Command{
	Use:   "info [project-name-or-id]",
	Short: "Show detailed information about a project",
	Long: `Show detailed information about a project on the Hub.

Displays project metadata including creation date, broker providers,
and agent count.

The project can be given by name or by project ID (UUID). If no project
is provided, the current project is used.

Examples:
  # Show info for the current project
  scion hub projects info

  # Show info for a project by name
  scion hub projects info my-project

  # Show info for a project by ID
  scion hub projects info 0b9a4c1e-2f3d-4e5a-8b6c-7d8e9f0a1b2c

  # Output as JSON
  scion hub projects info my-project --json`,
	Args: cobra.MaximumNArgs(1),
	RunE: runHubProjectsInfo,
}

// hubProjectsDeleteCmd deletes a project from the Hub
var hubProjectsDeleteCmd = &cobra.Command{
	Use:   "delete [project-name-or-id]",
	Short: "Delete a project from the Hub",
	Long: `Delete a project from the Hub.

This will remove the project and all associated broker provider relationships.

The Hub refuses to delete a project that still has agents (including agents
whose delete failed) and lists them; delete those agents first. With --force
the project is deleted anyway: its agent records are removed and the Hub asks
the runtime brokers to delete the agents, logging any failure.

The project can be given by name or by project ID (UUID). If no project
is provided, the current project is used.

Examples:
  # Delete the current project (with confirmation)
  scion hub projects delete

  # Delete a project by name (with confirmation)
  scion hub projects delete my-project

  # Delete a project by ID (with confirmation)
  scion hub projects delete 0b9a4c1e-2f3d-4e5a-8b6c-7d8e9f0a1b2c

  # Delete without confirmation
  scion hub projects delete my-project -y

  # Delete even though agents remain
  scion hub projects delete my-project --force`,
	Args: cobra.MaximumNArgs(1),
	RunE: runHubProjectsDelete,
}

// hubBrokersCmd lists runtime brokers on the Hub
var hubBrokersCmd = &cobra.Command{
	Use:     "brokers",
	Aliases: []string{"broker"},
	Short:   "List runtime brokers on the Hub",
	Long:    `List runtime brokers registered on the Hub.`,
	RunE:    runHubBrokers,
}

// hubBrokersInfoCmd shows detailed information about a broker
var hubBrokersInfoCmd = &cobra.Command{
	Use:   "info [broker-name]",
	Short: "Show detailed information about a broker",
	Long: `Show detailed information about a runtime broker on the Hub.

Displays broker metadata including name, status, version, last heartbeat,
capabilities, available profiles (legacy) or runtime target (flat), and
projects it provides for.

If no broker name is provided, the current host's broker is used (if registered).

Examples:
  # Show info for the current host's broker
  scion hub brokers info

  # Show info for a broker by name
  scion hub brokers info my-broker

  # Output as JSON
  scion hub brokers info my-broker --json`,
	Args: cobra.MaximumNArgs(1),
	RunE: runHubBrokersInfo,
}

// hubBrokersDeleteCmd deletes a broker from the Hub
var hubBrokersDeleteCmd = &cobra.Command{
	Use:   "delete [broker-name]",
	Short: "Delete a broker from the Hub",
	Long: `Delete a runtime broker from the Hub.

This will remove the broker registration and all associated project provider relationships.

Examples:
  # Delete a broker by name (with confirmation)
  scion hub brokers delete my-broker

  # Delete without confirmation
  scion hub brokers delete my-broker -y`,
	Args: cobra.MaximumNArgs(1),
	RunE: runHubBrokersDelete,
}

// hubEnableCmd is the removed 'scion hub enable'. It stays, hidden, for one
// release so that old scripts get guidance instead of an unknown-command
// error.
var hubEnableCmd = &cobra.Command{
	Use:    "enable",
	Short:  "Removed: the selected hub is used automatically",
	Hidden: true,
	RunE:   runHubEnable,
}

// hubDisableCmd is the removed 'scion hub disable'. It stays, hidden, for
// one release so that old scripts get guidance instead of an
// unknown-command error.
var hubDisableCmd = &cobra.Command{
	Use:    "disable",
	Short:  "Removed: local-only mode no longer exists",
	Hidden: true,
	RunE:   runHubDisable,
}

// hubLinkCmd links the current project to the Hub
var hubLinkCmd = &cobra.Command{
	Use:   "link",
	Short: "Link this project to the Hub",
	Long: `Link the current project to the Hub.

This command associates your local project with the Hub, enabling:
- Centralized agent coordination across multiple brokers
- Agent state synchronization
- Remote management via the Hub UI or API

The project will be created on the Hub if it doesn't exist, or linked
to an existing project with a matching name or git remote.

With no hub selected, start the local hub first with 'scion server start',
or add a remote one with 'scion hub add <name> <url>' and select it with
'scion use --hub <name>'. On the local hub the project is linked without a
confirmation prompt.

Examples:
  # Link the current project
  scion hub link

  # Link the global project
  scion hub link --global`,
	RunE: runHubLink,
}

// hubUnlinkCmd unlinks the current project from the Hub
var hubUnlinkCmd = &cobra.Command{
	Use:   "unlink",
	Short: "Unlink this project from the Hub",
	Long: `Unlink the current project from the Hub locally.

This command disables Hub integration for the project without removing
the project or its agents from the Hub. Other brokers can still manage
the project through the Hub.

Use 'scion hub link' to re-link the project later.

Examples:
  # Unlink the current project
  scion hub unlink

  # Unlink the global project
  scion hub unlink --global`,
	RunE: runHubUnlink,
}

// hubProjectsDeleteForce is `scion hub projects delete --force`.
var hubProjectsDeleteForce bool

var (
	hubProjectCreateSlug   string
	hubProjectCreateName   string
	hubProjectCreateBranch string
	hubProjectCreateMode   string
)

// hubProjectCreateCmd creates a project on the Hub, either from a git URL or
// as a hub-managed (non-git) project when no URL is given.
var hubProjectCreateCmd = &cobra.Command{
	Use:   "create [git-url]",
	Short: "Create a project on the Hub, from a git URL or hub-managed",
	Long: `Creates a new project on the Hub.

With a git URL, the project is anchored to that remote repository and can be
used to start agents without a local checkout of the repository. Multiple
projects can reference the same git URL. When the URL already has projects on
the Hub, the existing projects are shown and the new project receives a
serial-numbered slug (e.g., acme-widgets-1, acme-widgets-2).

Without a git URL, a hub-managed project (no git) is created. --name is
required and --branch is not allowed.

--workspace-mode sets how agents in the project get their /workspace. It is
set at create time only and cannot be changed later:
  shared              all agents share one workspace (default)
  per-agent           git: each agent gets its own clone
                      no git: each agent gets its own empty private directory
  worktree-per-agent  each agent gets its own git worktree (git only)
The Hub validates the value and rejects modes the project cannot use.

Examples:
  # Create from HTTPS URL
  scion hub projects create https://github.com/acme/widgets.git

  # Create from SSH URL
  scion hub projects create git@github.com:acme/widgets.git

  # Create with a specific branch
  scion hub projects create https://github.com/acme/widgets.git --branch release/v2

  # Create with a custom slug
  scion hub projects create https://github.com/acme/widgets.git --slug widgets

  # Create with a git worktree per agent
  scion hub projects create https://github.com/acme/widgets.git --workspace-mode worktree-per-agent

  # Create a hub-managed project (no git) with one shared workspace
  scion hub projects create --name "Research notes"

  # Create a hub-managed project where each agent starts in an empty private directory
  scion hub projects create --name scratch --workspace-mode per-agent`,
	Args: cobra.MaximumNArgs(1),
	RunE: runHubProjectCreate,
}

func init() {
	rootCmd.AddCommand(hubCmd)
	hubCmd.AddCommand(hubStatusCmd)
	hubCmd.AddCommand(hubProjectsCmd)
	hubCmd.AddCommand(hubBrokersCmd)
	hubCmd.AddCommand(hubEnableCmd)
	hubCmd.AddCommand(hubDisableCmd)
	hubCmd.AddCommand(hubLinkCmd)
	hubCmd.AddCommand(hubUnlinkCmd)
	hubCmd.AddCommand(hubHookCmd)

	// Project subcommands
	hubProjectsCmd.AddCommand(hubProjectsInfoCmd)
	hubProjectsCmd.AddCommand(hubProjectsDeleteCmd)
	hubProjectsCmd.AddCommand(hubProjectCreateCmd)

	// Broker subcommands
	hubBrokersCmd.AddCommand(hubBrokersInfoCmd)
	hubBrokersCmd.AddCommand(hubBrokersDeleteCmd)

	// Common flags
	hubProjectsCmd.Flags().IntVar(&hubProjectsLimit, "limit", 500, "Maximum number of projects to show")
	hubProjectsCmd.Flags().BoolVar(&hubProjectsAll, "all", false, "Return all projects without a limit")
	hubBrokersCmd.Flags().IntVar(&hubBrokersLimit, "limit", 50, "Maximum number of runtime brokers to show")
	hubBrokersCmd.Flags().BoolVar(&hubBrokersAll, "all", false, "Return all runtime brokers without a limit")

	// Project subcommand flags
	hubProjectsDeleteCmd.Flags().BoolVarP(&autoConfirm, "yes", "y", false, "Answer Yes to the confirmation prompt (required to confirm when stdin is not a terminal)")
	hubProjectsDeleteCmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Non-interactive mode: implies --yes (answers Yes to every confirmation), errors on ambiguous prompts")
	hubProjectsDeleteCmd.Flags().BoolVar(&hubProjectsDeleteForce, "force", false, "Delete the project even while it has agents that are not deleted yet; their records are removed and runtime deletes are best-effort")
	// Project create flags
	hubProjectCreateCmd.Flags().StringVar(&hubProjectCreateSlug, "slug", "", "Override the auto-derived slug")
	hubProjectCreateCmd.Flags().StringVar(&hubProjectCreateName, "name", "", "Human-friendly display name (defaults to repo name)")
	hubProjectCreateCmd.Flags().StringVar(&hubProjectCreateBranch, "branch", "", "Base branch for the project (defaults to detected default branch, or main)")
	hubProjectCreateCmd.Flags().StringVar(&hubProjectCreateMode, "workspace-mode", "", "Workspace mode: shared, per-agent or worktree-per-agent (git only); set at create time only")
	_ = hubProjectCreateCmd.RegisterFlagCompletionFunc("workspace-mode", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return []string{"shared", "per-agent", "worktree-per-agent"}, cobra.ShellCompDirectiveNoFileComp
	})

	// Broker subcommand flags
	hubBrokersDeleteCmd.Flags().BoolVarP(&autoConfirm, "yes", "y", false, "Answer Yes to the confirmation prompt (required to confirm when stdin is not a terminal)")
	hubBrokersDeleteCmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Non-interactive mode: implies --yes (answers Yes to every confirmation), errors on ambiguous prompts")
}

// authInfo describes the authentication method being used
type authInfo struct {
	Method      string // Human-readable description
	MethodType  string // Short type: "oauth", "bearer", "apikey", "devauth", "none"
	Source      string // Where the credentials came from
	IsDevAuth   bool   // Whether dev-auth is being used
	HasOAuth    bool   // Whether OAuth credentials are present
	OAuthCreds  *credentials.HubCredentials
	TokenExpiry *time.Time // Expiry time extracted from agent JWT, nil if unknown
}

// parseJWTExpiry extracts the expiry time from a JWT without verifying the signature.
// Returns nil if the token cannot be parsed or has no expiry claim.
func parseJWTExpiry(tokenString string) *time.Time {
	parts := strings.SplitN(tokenString, ".", 3)
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == nil {
		return nil
	}
	t := time.Unix(int64(*claims.Exp), 0)
	return &t
}

// printTokenExpiry prints the token expiry in a human-friendly format.
func printTokenExpiry(expiry time.Time) {
	when := clitime.Format(expiry, clitime.Full)
	if !expiry.After(clitime.Now()) {
		fmt.Printf("Expires:    %s (EXPIRED %s)\n", when, clitime.Ago(expiry))
		return
	}
	fmt.Printf("Expires:    %s (%s)\n", when, clitime.Relative(expiry))
}

// isLocalhostEndpoint is hubsync.IsLocalhostEndpoint: the loopback rule the
// CLI uses both to report a dev credential and to send one.
func isLocalhostEndpoint(endpoint string) bool {
	return hubsync.IsLocalhostEndpoint(endpoint)
}

// readAgentTokenFile reads the canonical agent token from ~/.scion/scion-token.
// Returns empty string if the file doesn't exist (e.g. not running in a
// container) or is refused. It is the shared reader in pkg/hubsync, so the
// CLI and hubsync read the file the same way.
func readAgentTokenFile() string {
	return hubsync.ReadAgentTokenFile()
}

// getAuthInfo determines what authentication method will be used for a given endpoint.
// Note: hub.token and hub.apiKey are deprecated and no longer checked.
func getAuthInfo(settings *config.Settings, endpoint string) authInfo {
	info := authInfo{
		Method:     "none",
		MethodType: "none",
	}

	// Check for OAuth credentials from scion hub auth login
	if endpoint != "" {
		if creds, err := credentials.Load(endpoint); err == nil && creds.AccessToken != "" {
			info.Method = "OAuth"
			info.MethodType = "oauth"
			info.Source = "scion hub auth login"
			info.HasOAuth = true
			info.OAuthCreds = creds
			return info
		}
	}

	// Check for agent auth token from canonical token file or bootstrap env var.
	// When the endpoint is localhost and dev auth is available, prefer dev auth
	// over a non-dev agent token — the scion-token may be stale from a previous
	// remote hub connection while the dev-token was written by the running local server.
	// Not for hub-managed agents (config.IsHubManagedAgent()): inside a
	// broker-started container the scion-token is freshly minted for this Hub,
	// not stale, and dev auth doesn't carry the per-agent identity some
	// endpoints require — see the comment on createHubClient in
	// pkg/hubsync/sync.go.
	if token := readAgentTokenFile(); token != "" {
		if apiclient.IsDevToken(token) {
			info.Method = "Agent token (dev)"
			info.MethodType = "agent_token"
			info.Source = "scion-token file"
			info.IsDevAuth = true
			info.TokenExpiry = parseJWTExpiry(token)
			return info
		}
		if isLocalhostEndpoint(endpoint) && !config.IsHubManagedAgent() {
			if devToken, devSource := apiclient.ResolveDevTokenWithSource(); devToken != "" {
				util.Debugf("Skipping non-dev agent token from scion-token file; using dev auth (%s) for localhost endpoint", devSource)
				info.Method = "Dev auth"
				info.MethodType = "devauth"
				info.Source = devSource
				info.IsDevAuth = true
				return info
			}
		}
		info.Method = "Agent token"
		info.MethodType = "agent_token"
		info.Source = "scion-token file"
		info.TokenExpiry = parseJWTExpiry(token)
		return info
	}
	if token := os.Getenv("SCION_AUTH_TOKEN"); token != "" {
		if apiclient.IsDevToken(token) {
			info.Method = "Agent token (dev)"
			info.MethodType = "agent_token"
			info.Source = "SCION_AUTH_TOKEN env"
			info.IsDevAuth = true
		} else {
			info.Method = "Agent token"
			info.MethodType = "agent_token"
			info.Source = "SCION_AUTH_TOKEN env"
		}
		info.TokenExpiry = parseJWTExpiry(token)
		return info
	}

	// Check for legacy agent-mode token
	if token := os.Getenv("SCION_HUB_TOKEN"); token != "" {
		info.Method = "Bearer token"
		info.MethodType = "bearer"
		info.Source = "SCION_HUB_TOKEN env"
		return info
	}

	// Check for dev auth
	token, source := apiclient.ResolveDevTokenWithSource()
	if token != "" {
		info.Method = "Dev auth"
		info.MethodType = "devauth"
		info.Source = source
		info.IsDevAuth = true
		return info
	}

	return noCredentialAuthInfo()
}

// noCredentialAuthInfo is the authInfo for a hub the CLI has no credential
// for: proxy auth when transport auth is active, otherwise none.
//
// Proxy-auth mode: transport auth is active but no PAT/token configured.
// This checks only transport auth presence, not hub proxy mode, because:
// (a) getAuthInfo is informational — it doesn't enforce access control,
// (b) the client cannot know the hub's proxy-auth mode at this point,
// (c) the hub validates the IAP assertion server-side, which is the real guard.
func noCredentialAuthInfo() authInfo {
	if src, err := transportauth.FromEnv(); (src != nil && err == nil) || transportauth.HasEnvTransportConfig() {
		return authInfo{
			Method:     "Proxy-auth (transport)",
			MethodType: "proxy-auth",
			Source:     "transport auth",
		}
	}
	return authInfo{Method: "none", MethodType: "none"}
}

// scopeDevAuth limits a dev token to the hubs that can accept it. A dev
// token is valid only on the workstation server that wrote it, which
// listens on a loopback address, so for any other hub info is replaced by
// what getAuthInfo gives without a dev token (noCredentialAuthInfo: proxy
// auth when transport auth is active, otherwise none). 'scion use', 'hub
// status' and 'hub list' report a hub's credential with this rule.
func scopeDevAuth(info authInfo, endpoint string) authInfo {
	if info.IsDevAuth && !isLocalhostEndpoint(endpoint) {
		info = noCredentialAuthInfo()
	}
	return info
}

func getHubClient(settings *config.Settings) (hubclient.Client, error) {
	c, _, err := getHubClientWithAuthSource(settings)
	return c, err
}

// getHubClientUAT is getHubClient that also reports whether the client
// sends a user access token (see authSourceIsUserAccessToken).
func getHubClientUAT(settings *config.Settings) (hubclient.Client, bool, error) {
	c, source, err := getHubClientWithAuthSource(settings)
	if err != nil {
		return nil, false, err
	}
	return c, authSourceIsUserAccessToken(source), nil
}

// authSourceIsUserAccessToken reports whether a client whose credential
// came from source (a hubAuthSource value) sends a user access token: the
// SCION_HUB_TOKEN credential holding one. It is the rule of
// hubsync.UsesUserAccessToken for clients built by getHubClient, which do
// not report a hubsync.CredentialKind. A user access token sees the project
// list only with project:list, so an empty project lookup under one most
// likely means a missing scope (ptone/scion#5294).
func authSourceIsUserAccessToken(source string) bool {
	return source == hubAuthSourceEnvHubToken && hubsync.IsUserAccessToken(os.Getenv("SCION_HUB_TOKEN"))
}

// hubClientForEndpoint returns a client for the hub at endpoint, with the
// credential getHubClient would choose for that endpoint.
func hubClientForEndpoint(settings *config.Settings, endpoint string) (hubclient.Client, error) {
	c, _, err := hubClientAndAuthSourceForEndpoint(settings, endpoint)
	return c, err
}

// Hub credential sources, as "scion doctor" reports them (hub.auth.source
// in its JSON output). Each names where the credential came from, never
// the credential itself.
const (
	hubAuthSourceHubProfile     = "hub_profile"
	hubAuthSourceStoredLogin    = hubsync.AuthSourceStoredLogin
	hubAuthSourceAgentTokenFile = hubsync.AuthSourceAgentTokenFile
	hubAuthSourceEnvAuthToken   = hubsync.AuthSourceEnvAuthToken
	hubAuthSourceEnvHubToken    = hubsync.AuthSourceEnvHubToken
	hubAuthSourceDev            = hubsync.AuthSourceDev
	// hubAuthSourceTransport: no Hub credential, only the transport
	// (proxy) credential from the environment or hubs.<name>.transport.
	hubAuthSourceTransport = "transport"
	hubAuthSourceNone      = "none"
)

// getHubClientWithAuthSource is getHubClient that also names the source
// of the credential the client sends (a hubAuthSource value).
func getHubClientWithAuthSource(settings *config.Settings) (hubclient.Client, string, error) {
	// With a hub profile selected, the client comes only from the profile:
	// none of the credentials below is read, and there is no fallback.
	if hubProfileSelected() {
		c, err := openHubProfileClient()
		return c, hubAuthSourceHubProfile, err
	}
	endpoint := invocationHubEndpoint()
	if endpoint == "" {
		return nil, "", errHubNotConfigured
	}
	return hubClientAndAuthSourceForEndpoint(settings, endpoint)
}

// hubClientAndAuthSourceForEndpoint is hubClientForEndpoint that also
// names the source of the credential it chose (a hubAuthSource value).
// Auth priority is delegated to hubsync.SelectHubCredential (shared with
// hubsync.createHubClient, ptone/scion#2213), and effective-hub transport
// auth (environment or hubs.<name>.transport) is applied via
// resolveEffectiveHubTransport (ptone/scion#9808).
func hubClientAndAuthSourceForEndpoint(settings *config.Settings, endpoint string) (hubclient.Client, string, error) {
	// Get auth info for logging
	info := getAuthInfo(settings, endpoint)
	sel := hubsync.SelectHubCredential(endpoint)

	util.Debugf("Hub client auth: %s (source: %s)", info.Method, info.Source)
	util.Debugf("Hub endpoint: %s", config.RedactURL(endpoint))

	// The transport rule (newUserHubClient) applies to every credential.
	// The one exception is the broker-injected agent token sent to exactly
	// the broker-injected endpoint inside a hub-managed agent
	// (hubsync.NewInjectedAgentHubClient checks all of that itself).
	if sel.Kind == hubsync.CredentialKindAgentToken {
		if c, ok := hubsync.NewInjectedAgentHubClient(endpoint, hubClientTimeout); ok {
			return c, sel.Source, nil
		}
	}

	// Apply the transport rule before resolving any transport-layer credential
	// (which may initialize ADC or hit the metadata server).
	if err := checkUserHubTransport(endpoint); err != nil {
		return nil, "", err
	}

	opts := []hubclient.Option{hubclient.WithTimeout(hubClientTimeout)}
	if sel.Option != nil {
		opts = append(opts, sel.Option)
	}

	transportSrc, transportMode, err := resolveEffectiveHubTransport(endpoint)
	if err != nil {
		return nil, "", err
	}
	if transportSrc != nil {
		opts = append(opts, hubclient.WithTransportAuth(transportSrc, transportMode))
	}

	source := sel.Source
	if source == "" {
		if transportSrc != nil {
			source = hubAuthSourceTransport
		} else {
			source = hubAuthSourceNone
		}
	}

	c, err := newUserHubClient(endpoint, opts...)
	return c, source, err
}

// hubClientTimeout is the client timeout of hub requests. A synchronous
// agent create can take longer and gets hubCreateRequestTimeout instead.
const hubClientTimeout = 30 * time.Second

// hubEndpointScope describes where the effective hub endpoint comes from.
type hubEndpointScope struct {
	// Endpoint is the resolved value.
	Endpoint string
	// Source is the JSON source value shared with 'scion use': "flag",
	// "env", "directory", "context" or "none".
	Source string
	// Label is the display label of Source, as 'scion use' shows it.
	Label string
	// Inherited is true when a project-scoped invocation uses a hub that
	// does not come from the project: the environment's or the current
	// hub (as the global settings' endpoint was before the hub list).
	Inherited bool
}

// getHubEndpointScope determines where the hub endpoint comes from, with
// the same sources and labels as bare 'scion use' (describeUseTarget).
func getHubEndpointScope(isGlobal bool, t useTarget) hubEndpointScope {
	s := hubEndpointScope{Endpoint: t.HubEndpoint, Source: t.HubSource, Label: t.HubLabel}
	if !isGlobal && (t.HubSource == useSourceContext || t.HubSource == useSourceEnv) {
		s.Inherited = true
	}
	return s
}

// endpointSourceNote returns the line hub status prints under the endpoint
// to say where it came from, or "" when nothing is printed.
func endpointSourceNote(s hubEndpointScope) string {
	if s.Source == "" || s.Source == useSourceNone || s.Label == "" {
		return ""
	}
	return fmt.Sprintf("            (%s)", s.Label)
}

// redactEndpointIn returns text (an error message that may quote the hub
// URL, or a URL built from it) with the user info of endpoint redacted as
// config.RedactURL does. An endpoint that does not parse, whose user info
// the shared rule cannot delimit (urlredact.Undelimited), or that holds an
// '@' the parser does not read as user info (a password that reads as a
// port and a path, as in https://u:1234/x@h, or a token followed by a
// path) is replaced whole instead (see redactUnparsedEndpointIn). Hub URLs
// must not contain '@' (config.ValidateHubURL), so such an endpoint can
// only come from a source that skipped the validator.
func redactEndpointIn(text, endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || urlredact.Undelimited(endpoint) || (u.User == nil && strings.Contains(endpoint, "@")) {
		return redactUnparsedEndpointIn(text, endpoint)
	}
	if u.User == nil {
		return text
	}
	r, err := url.Parse(config.RedactURL(endpoint))
	if err != nil || r.User == nil {
		// Not reached (the redacted form of a delimited URL parses with
		// its user info); mask any user info all the same.
		return urlredact.RedactUserInfoIn(text, urlredact.Mask)
	}
	masked := "//" + r.User.String() + "@"
	// The user info as url.URL writes it, and as written in endpoint.
	text = strings.ReplaceAll(text, "//"+u.User.String()+"@", masked)
	if _, rest, ok := strings.Cut(endpoint, "//"); ok {
		authority, _, _ := strings.Cut(rest, "/")
		if at := strings.LastIndex(authority, "@"); at > 0 {
			text = strings.ReplaceAll(text, "//"+authority[:at]+"@", masked)
		}
	}
	return text
}

// redactedHubURL replaces, whole, a hub URL whose user info cannot be
// located (see redactUnparsedEndpointIn).
const redactedHubURL = "[redacted hub URL]"

// redactUnparsedEndpointIn is redactEndpointIn for an endpoint whose user
// info cannot be located: it fails closed. Every occurrence of the
// endpoint in text is replaced whole, both as given and as %q writes it
// (Go quotes URLs that way in its errors, escaping control and other
// special characters), every rendering of the part of it that may be user
// info is replaced (endpointUserInfo), and the user info of any URL still
// in text is masked by the shared rule (urlredact.RedactUserInfoIn).
func redactUnparsedEndpointIn(text, endpoint string) string {
	if endpoint != "" {
		text = strings.ReplaceAll(text, endpoint, redactedHubURL)
		text = strings.ReplaceAll(text, config.QuotedBody(endpoint), redactedHubURL)
		text = config.RedactSecretForms(text, endpointUserInfo(endpoint))
	}
	return urlredact.RedactUserInfoIn(text, urlredact.Mask)
}

// endpointUserInfo returns the part of an endpoint that may be user info,
// read from the string itself: the text after "://" (or from the start,
// without one) up to its last '@'. The whole span is taken, path included,
// because the endpoint reaches here only when its user info cannot be
// delimited: replacing more than the user info is safe, less is not. It
// returns "" when the endpoint holds no '@'.
func endpointUserInfo(endpoint string) string {
	rest := endpoint
	if _, after, ok := strings.Cut(endpoint, "://"); ok {
		rest = after
	}
	if at := strings.LastIndex(rest, "@"); at > 0 {
		return rest[:at]
	}
	return ""
}

// hubLinkJSONResult is the --format json result of 'hub link'. The
// endpoint is shown without user info.
func hubLinkJSONResult(projectName, projectID, hubProjectID, endpoint string) ActionResult {
	return ActionResult{
		Status:  "success",
		Command: "hub link",
		Message: fmt.Sprintf("Project '%s' is now linked to the Hub.", projectName),
		Details: map[string]interface{}{
			"project":      projectName,
			"projectId":    projectID,
			"hubProjectId": hubProjectID,
			"endpoint":     config.RedactURL(endpoint),
		},
	}
}

// hubStatusName returns the nickname of the hub at endpoint for hub
// status, or "-" when the endpoint has no entry in the hub list.
func hubStatusName(c *config.CLIContext, endpoint string) string {
	if c != nil {
		if name, _ := c.HubByEndpoint(endpoint); name != "" {
			return name
		}
	}
	return "-"
}

func runHubStatus(cmd *cobra.Command, args []string) error {

	// With a hub profile, report the profile session and gate on it.
	if hubProfileSelected() {
		return runHubProfileStatus(cmd)
	}

	// Resolve project path to find project settings
	resolvedPath, isGlobal, err := config.ResolveProjectPath(projectPath)
	if err != nil {
		return fmt.Errorf("failed to resolve project path: %w", err)
	}

	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	endpoint := invocationHubEndpoint()
	localWorkstation := endpoint != "" && isLocalWorkstationEndpoint(endpoint)
	deprecated := deprecatedHubModeKeys(settings)

	// The effective target, as bare 'scion use' computes it: the source of
	// the endpoint, and the project selected with 'scion use' when there
	// is no directory project.
	var cliCtx *config.CLIContext
	if !contextDisabled(resolveMode()) {
		cliCtx = loadUseContext(cmd.ErrOrStderr())
	}
	if cliCtx == nil {
		cliCtx = &config.CLIContext{}
	}
	target := describeUseTarget(cliCtx)
	hubName := hubStatusName(cliCtx, endpoint)

	// Determine where the endpoint comes from
	endpointScope := getHubEndpointScope(isGlobal, target)

	// Get authentication info: the credential this hub can accept.
	authInfo := scopeDevAuth(getAuthInfo(settings, endpoint), endpoint)

	if isJSONOutput() {
		status := map[string]interface{}{
			"hub":               hubName,
			"endpoint":          config.RedactURL(endpoint),
			"endpointSource":    endpointScope.Source,
			"endpointInherited": endpointScope.Inherited,
			"configured":        hubConfigured(),
			"localWorkstation":  localWorkstation,
			"projectId":         settings.ProjectID,
			"scionVersionLocal": version.Short(),
		}
		if len(deprecated) > 0 {
			status["deprecatedSettings"] = deprecated
		}
		if settings.Hub != nil {
			status["brokerId"] = settings.Hub.BrokerID
			status["hasBrokerToken"] = settings.Hub.BrokerToken != ""
		}

		// Add auth info to JSON output
		status["authMethod"] = authInfo.MethodType
		status["authSource"] = authInfo.Source
		status["bearerSource"] = bearerSourceLabel(authInfo)
		status["isDevAuth"] = authInfo.IsDevAuth

		// Try to connect and get health, then verify auth
		if endpoint != "" {
			client, err := getHubClient(settings)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if health, err := client.Health(ctx); err == nil {
					status["connected"] = true
					status["hubVersion"] = health.Version
					status["hubStatus"] = health.Status
					status["scionVersionServer"] = health.ScionVersion

					// Verify auth against server
					jsonAuthVerified := false
					if authInfo.MethodType != "none" {
						meCtx, meCancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer meCancel()
						if meUser, meErr := client.Auth().Me(meCtx); meErr == nil {
							status["authVerified"] = true
							jsonAuthVerified = true
							status["authUser"] = map[string]string{
								"id":          meUser.ID,
								"email":       meUser.Email,
								"displayName": meUser.DisplayName,
								"role":        meUser.Role,
							}
						} else {
							status["authVerified"] = false
						}
					}

					// Add OAuth expiration if applicable
					if authInfo.HasOAuth && authInfo.OAuthCreds != nil && !authInfo.OAuthCreds.ExpiresAt.IsZero() {
						status["authExpires"] = authInfo.OAuthCreds.ExpiresAt.UTC().Format(time.RFC3339)
					}

					// Add project context to JSON output
					if target.ProjectSource == useSourceContext {
						status["projectContext"] = getContextProjectJSON(client, target, jsonAuthVerified)
					} else {
						status["projectContext"] = getProjectContextJSON(client, resolvedPath, isGlobal, settings, jsonAuthVerified)
					}
				} else {
					status["connected"] = false
					status["error"] = redactEndpointIn(err.Error(), endpoint)
				}
			}
		}

		return outputJSON(status)
	}

	// Determine scope label for display
	scopeLabel := "project"
	if isGlobal {
		scopeLabel = "global"
	}

	// Text output
	fmt.Println("Hub Status")
	fmt.Println("==========")
	fmt.Printf("Scope:      %s\n", scopeLabel)
	fmt.Printf("Hub:        %s\n", hubName)
	fmt.Printf("Endpoint:   %s\n", valueOrNone(config.RedactURL(endpoint)))
	if note := endpointSourceNote(endpointScope); note != "" {
		fmt.Println(note)
	}
	if !hubConfigured() {
		fmt.Println("            " + errHubNotConfigured.Error())
	} else {
		fmt.Printf("Local workstation: %s\n", yesNo(localWorkstation))
	}

	fmt.Printf("Project ID: %s\n", hubStatusProjectID(settings, target))
	if settings.Hub != nil {
		fmt.Printf("Broker ID:  %s\n", valueOrNone(settings.Hub.BrokerID))
	}
	if len(deprecated) > 0 {
		fmt.Printf("Note:       %s set in settings; deprecated and ignored (local-only mode was removed)\n", strings.Join(deprecated, ", "))
	}

	// Create hub client early so we can use it for auth verification and health checks
	var client hubclient.Client
	var health *hubclient.HealthResponse
	var clientErr error
	var healthErr error
	authVerified := false

	if endpoint != "" {
		client, clientErr = getHubClient(settings)
		if clientErr == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			health, healthErr = client.Health(ctx)
			healthErr = hubclient.HintProxyError(healthErr)
		}
	}

	// Authentication status section
	fmt.Println()
	fmt.Println("Authentication")
	fmt.Println("--------------")
	if authInfo.MethodType == "none" {
		fmt.Println("Status:     Not authenticated")
		fmt.Println("            Run 'scion hub auth login' to authenticate.")
	} else if client != nil {
		// Verify auth against the server by calling an authenticated endpoint
		meCtx, meCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer meCancel()
		meUser, meErr := client.Auth().Me(meCtx)
		if meErr != nil {
			fmt.Println("Status:     Not authenticated")
			fmt.Printf("Method:     %s (configured but not accepted by server)\n", authInfo.Method)
			fmt.Printf("Source:     %s\n", bearerSourceLabel(authInfo))
			fmt.Println("            Run 'scion hub auth login' to authenticate.")
		} else {
			authVerified = true
			fmt.Printf("Method:     %s\n", authInfo.Method)
			fmt.Printf("Source:     %s\n", bearerSourceLabel(authInfo))
			if authInfo.IsDevAuth {
				fmt.Println("            (development mode - not for production use)")
			}
			if meUser != nil {
				if meUser.DisplayName != "" || meUser.Email != "" {
					fmt.Printf("User:       %s (%s)\n", meUser.DisplayName, meUser.Email)
				}
				if meUser.Role != "" {
					fmt.Printf("Role:       %s\n", meUser.Role)
				}
			}
			if authInfo.HasOAuth && authInfo.OAuthCreds != nil && !authInfo.OAuthCreds.ExpiresAt.IsZero() {
				if time.Now().After(authInfo.OAuthCreds.ExpiresAt) {
					fmt.Printf("Expires:    %s (EXPIRED)\n", clitime.Format(authInfo.OAuthCreds.ExpiresAt, clitime.Full))
				} else {
					fmt.Printf("Expires:    %s\n", clitime.Format(authInfo.OAuthCreds.ExpiresAt, clitime.Full))
				}
			}
			if authInfo.TokenExpiry != nil {
				printTokenExpiry(*authInfo.TokenExpiry)
			}
		}
	} else {
		// Can't reach server to verify - show local auth info only
		fmt.Printf("Method:     %s (not verified - server unreachable)\n", authInfo.Method)
		fmt.Printf("Source:     %s\n", bearerSourceLabel(authInfo))
		if authInfo.IsDevAuth {
			fmt.Println("            (development mode - not for production use)")
		}
		if authInfo.TokenExpiry != nil {
			printTokenExpiry(*authInfo.TokenExpiry)
		}
	}

	// Hub Server section
	if endpoint != "" {
		if clientErr != nil {
			fmt.Printf("\nConnection: failed (%s)\n", redactEndpointIn(clientErr.Error(), endpoint))
			return nil
		}

		fmt.Println()
		fmt.Println("Hub Server")
		fmt.Println("----------")
		if health == nil {
			if healthErr != nil {
				// Split multi-line errors (e.g. hint appended by HintProxyError)
				// so that only the primary error appears on the "Connection: failed"
				// line and the hint is printed separately beneath it.
				errStr := redactEndpointIn(healthErr.Error(), endpoint)
				if nl := strings.IndexByte(errStr, '\n'); nl >= 0 {
					fmt.Printf("Connection: failed (%s)\n", errStr[:nl])
					fmt.Println(errStr[nl+1:])
				} else {
					fmt.Printf("Connection: failed (%s)\n", errStr)
				}
			} else {
				fmt.Printf("Connection: failed\n")
			}
		} else {
			fmt.Printf("Connection: ok\n")
			fmt.Printf("Hub Version: %s\n", health.Version)
			fmt.Printf("Hub Status:  %s\n", health.Status)
			fmt.Printf("Scion Version (Server): %s\n", valueOrNone(health.ScionVersion))
			fmt.Printf("Scion Version (Local):  %s\n", version.Short())

			// Show project context: the project selected with 'scion use'
			// outside a project directory, otherwise the directory's.
			if target.ProjectSource == useSourceContext {
				printContextProject(client, target, hubName, authVerified)
			} else {
				printProjectContext(client, resolvedPath, isGlobal, settings, authVerified)
			}
		}
	}

	return nil
}

// hubStatusProjectID returns the value of the Project ID line of hub status.
// Outside a project directory with a project selected with 'scion use', it
// is that project's hub ID, marked as the current context, as in the
// Project Context section. Otherwise it is the project_id of the resolved
// settings.
func hubStatusProjectID(settings *config.Settings, t useTarget) string {
	if t.ProjectSource == useSourceContext && t.ProjectID != "" {
		return t.ProjectID + " (current context)"
	}
	return valueOrNone(settings.ProjectID)
}

// printProjectContext prints information about the current project's registration and available brokers.
func printProjectContext(client hubclient.Client, projectPath string, isGlobal bool, settings *config.Settings, authVerified bool) {
	// Determine project name from path
	projectName := config.GetProjectName(projectPath)
	if isGlobal {
		projectName = "global"
	}

	fmt.Println()
	fmt.Println("Project Context")
	fmt.Println("---------------")
	fmt.Printf("Project:      %s\n", projectName)
	if isGlobal {
		fmt.Printf("Type:       user global\n")
	} else {
		fmt.Printf("Type:       project\n")
	}

	// If not authenticated, we can't query the Hub for project info
	if !authVerified {
		fmt.Printf("Linked:     unknown (not authenticated)\n")
		fmt.Println()
		fmt.Println("Authenticate with 'scion hub auth login' to view project status.")
		return
	}

	// Get git remote for this project (if not global)
	var gitRemote string
	if !isGlobal {
		gitRemote = util.GetGitRemoteDir(filepath.Dir(projectPath))
		if gitRemote != "" {
			fmt.Printf("Git Remote: %s\n", config.RedactURL(gitRemote))
		}
	}

	// hub.linked is tri-state: false after 'scion hub unlink', unset when
	// the project was never linked (it is linked on first use on the local
	// hub), true once linked. Only a recorded link is looked up on the Hub.
	switch linked := hubsync.ProjectLinkedSetting(projectPath, isGlobal); {
	case linked != nil && !*linked:
		fmt.Printf("Linked: no (unlinked locally)\n")
		fmt.Println()
		fmt.Println("Run 'scion hub link' to re-link this project with the Hub.")
		return
	case linked == nil:
		fmt.Printf("Linked: no\n")
		fmt.Println()
		fmt.Println("Run 'scion hub link' to link this project with the Hub.")
		return
	}

	// Check if project is linked to the Hub
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var linkedProject *hubclient.Project

	// First try hub.projectId (explicit link), then fall back to project_id
	hubProjectID := settings.GetHubProjectID()
	if hubProjectID != "" {
		project, err := client.Projects().Get(ctx, hubProjectID)
		if err == nil {
			linkedProject = project
		}
	}
	if linkedProject == nil && settings.ProjectID != "" {
		project, err := client.Projects().Get(ctx, settings.ProjectID)
		if err == nil {
			linkedProject = project
		}
	}

	// If not found by ID and we have a git remote, try by git remote
	if linkedProject == nil && gitRemote != "" {
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			GitRemote: util.NormalizeGitRemote(gitRemote),
		})
		if err == nil && len(resp.Projects) > 0 {
			linkedProject = &resp.Projects[0]
		}
	}

	// If still not found and global, try by name
	if linkedProject == nil && isGlobal {
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Name: "global",
		})
		if err == nil && len(resp.Projects) > 0 {
			linkedProject = &resp.Projects[0]
		}
	}

	if linkedProject == nil {
		fmt.Printf("Linked: no (project not found on Hub)\n")
		fmt.Println()
		fmt.Println("Run 'scion hub link' to re-link this project with the Hub.")
		return
	}

	fmt.Printf("Linked: yes\n")
	fmt.Printf("Hub Project:  %s (ID: %s)\n", linkedProject.Name, linkedProject.ID)
	printProjectBrokers(ctx, client, linkedProject.ID)
}

// printContextProject prints the Project Context section of hub status for
// the project selected with 'scion use' (no directory project applies).
func printContextProject(client hubclient.Client, t useTarget, hubName string, authVerified bool) {
	fmt.Println()
	fmt.Println("Project Context")
	fmt.Println("---------------")
	fmt.Printf("Project:    %s\n", valueOrNone(t.ProjectSlug))
	fmt.Printf("Type:       hub project (current context)\n")
	if !authVerified {
		fmt.Println()
		fmt.Println("Authenticate with 'scion hub auth login' to view project status.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	project, err := client.Projects().Get(ctx, t.ProjectID)
	if err != nil || project == nil {
		fmt.Println()
		fmt.Printf("The current project '%s' (hub '%s') was not found; run 'scion use' to pick another.\n", contextProjectDisplayName(t), hubName)
		return
	}
	fmt.Printf("Hub Project:  %s (ID: %s)\n", project.Name, project.ID)
	printProjectBrokers(ctx, client, project.ID)
}

// contextProjectDisplayName returns the slug of the context project, or
// its ID when the slug is not known.
func contextProjectDisplayName(t useTarget) string {
	if t.ProjectSlug != "" {
		return t.ProjectSlug
	}
	return t.ProjectID
}

// getContextProjectJSON returns the projectContext of hub status JSON for
// the project selected with 'scion use'.
func getContextProjectJSON(client hubclient.Client, t useTarget, authVerified bool) map[string]interface{} {
	result := map[string]interface{}{
		"name":         contextProjectDisplayName(t),
		"type":         "hub project",
		"source":       useSourceContext,
		"hubProjectId": t.ProjectID,
	}
	if !authVerified {
		result["reason"] = "not authenticated"
		return result
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	project, err := client.Projects().Get(ctx, t.ProjectID)
	if err != nil || project == nil {
		result["reason"] = "not found on the hub"
		return result
	}
	result["hubProjectName"] = project.Name
	addProjectBrokersJSON(ctx, client, project.ID, result)
	return result
}

// printProjectBrokers prints the runtime brokers of a hub project for hub
// status. Skipped in agent mode because runtime broker listing is user-only.
func printProjectBrokers(ctx context.Context, client hubclient.Client, projectID string) {
	if resolveMode() == ModeAgent {
		return
	}
	brokersResp, err := client.RuntimeBrokers().List(ctx, &hubclient.ListBrokersOptions{
		ProjectID: projectID,
	})
	if err != nil {
		fmt.Printf("Brokers:    (error fetching: %s)\n", redactEndpointIn(err.Error(), invocationHubEndpoint()))
		return
	}

	if len(brokersResp.Brokers) == 0 {
		fmt.Printf("Brokers:    none\n")
		return
	}

	// Count only online brokers as "available"
	onlineCount := 0
	for _, broker := range brokersResp.Brokers {
		if broker.Status == "online" {
			onlineCount++
		}
	}

	fmt.Printf("Brokers:    %d available\n", onlineCount)
	for _, broker := range brokersResp.Brokers {
		statusIndicator := ""
		if broker.Status == "online" {
			statusIndicator = "[online]"
		} else {
			statusIndicator = fmt.Sprintf("[%s]", broker.Status)
		}
		fmt.Printf("  - %s %s\n", broker.Name, statusIndicator)
	}
}

// getProjectContextJSON returns project context information for JSON output.
func getProjectContextJSON(client hubclient.Client, projectPath string, isGlobal bool, settings *config.Settings, authVerified bool) map[string]interface{} {
	result := make(map[string]interface{})

	// Determine project name from path
	projectName := config.GetProjectName(projectPath)
	if isGlobal {
		projectName = "global"
	}

	result["name"] = projectName
	result["isGlobal"] = isGlobal
	if isGlobal {
		result["type"] = "user global"
	} else {
		result["type"] = "project"
	}

	// If not authenticated, we can't query the Hub for project info
	if !authVerified {
		result["linked"] = "unknown"
		result["reason"] = "not authenticated"
		return result
	}

	// Get git remote for this project (if not global)
	var gitRemote string
	if !isGlobal {
		gitRemote = util.GetGitRemoteDir(filepath.Dir(projectPath))
		if gitRemote != "" {
			result["gitRemote"] = config.RedactURL(gitRemote)
		}
	}

	// hub.linked is tri-state (see printProjectContext): an unlink is
	// reported as unlinkedLocally; a never-linked project as not linked.
	switch linked := hubsync.ProjectLinkedSetting(projectPath, isGlobal); {
	case linked != nil && !*linked:
		result["linked"] = false
		result["unlinkedLocally"] = true
		return result
	case linked == nil:
		result["linked"] = false
		return result
	}

	// Check if project is linked to the Hub
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var linkedProject *hubclient.Project

	// First try hub.projectId (explicit link), then fall back to project_id
	hubProjectID := settings.GetHubProjectID()
	if hubProjectID != "" {
		project, err := client.Projects().Get(ctx, hubProjectID)
		if err == nil {
			linkedProject = project
		}
	}
	if linkedProject == nil && settings.ProjectID != "" {
		project, err := client.Projects().Get(ctx, settings.ProjectID)
		if err == nil {
			linkedProject = project
		}
	}

	// If not found by ID and we have a git remote, try by git remote
	if linkedProject == nil && gitRemote != "" {
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			GitRemote: util.NormalizeGitRemote(gitRemote),
		})
		if err == nil && len(resp.Projects) > 0 {
			linkedProject = &resp.Projects[0]
		}
	}

	// If still not found and global, try by name
	if linkedProject == nil && isGlobal {
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Name: "global",
		})
		if err == nil && len(resp.Projects) > 0 {
			linkedProject = &resp.Projects[0]
		}
	}

	if linkedProject == nil {
		result["linked"] = false
		return result
	}

	result["linked"] = true
	result["hubProjectId"] = linkedProject.ID
	result["hubProjectName"] = linkedProject.Name
	addProjectBrokersJSON(ctx, client, linkedProject.ID, result)
	return result
}

// addProjectBrokersJSON adds the runtime brokers of a hub project to a hub
// status projectContext. Skipped in agent mode because runtime broker listing
// is user-only.
func addProjectBrokersJSON(ctx context.Context, client hubclient.Client, projectID string, result map[string]interface{}) {
	if resolveMode() == ModeAgent {
		return
	}
	brokersResp, err := client.RuntimeBrokers().List(ctx, &hubclient.ListBrokersOptions{
		ProjectID: projectID,
	})
	if err != nil {
		result["brokersError"] = redactEndpointIn(err.Error(), invocationHubEndpoint())
		return
	}

	brokers := make([]map[string]interface{}, 0, len(brokersResp.Brokers))
	for _, broker := range brokersResp.Brokers {
		brokers = append(brokers, map[string]interface{}{
			"id":     broker.ID,
			"name":   broker.Name,
			"status": broker.Status,
		})
	}
	result["brokers"] = brokers
}

func runHubProjects(cmd *cobra.Command, args []string) error {

	// If a project name is provided, show info for that project
	if len(args) == 1 {
		if hubProjectsAll || (cmd != nil && cmd.Flags().Changed("limit")) {
			return fmt.Errorf("cannot use --limit or --all when specifying a project name or ID")
		}
		return runHubProjectsInfo(cmd, args)
	}

	if err := validateListLimitFlags(cmd, hubProjectsLimit, hubProjectsAll, "limit", "all"); err != nil {
		return err
	}

	_, client, err := loadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := listRequestContext(cmdContext(cmd), hubProjectsAll)
	defer cancel()

	pageRes, err := fetchListPages(ctx, hubProjectsLimit, hubProjectsAll, 1000, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.Project, string, int, error) {
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Page: apiclient.PageOptions{
				Limit:  pageLimit,
				Cursor: cursor,
			},
		})
		if err != nil {
			return nil, "", 0, err
		}
		return resp.Projects, resp.Page.NextCursor, resp.Page.TotalCount, nil
	})
	if err != nil {
		return fmt.Errorf("failed to list projects: %w", err)
	}

	if isJSONOutput() {
		out := struct {
			Projects  []hubclient.Project `json:"projects"`
			Total     int                 `json:"total"`
			Truncated bool                `json:"truncated"`
		}{
			Projects:  pageRes.Items,
			Total:     pageRes.TotalCount,
			Truncated: pageRes.Truncated,
		}
		if err := outputJSON(out); err != nil {
			return err
		}
		printListTruncationNotice(os.Stderr, len(pageRes.Items), pageRes.TotalCount, pageRes.Truncated, "projects", "limit", "all")
		return nil
	}

	if len(pageRes.Items) == 0 {
		fmt.Println("No projects found")
		return nil
	}

	// Fetch brokers to map IDs to names for the "Default Broker" column
	brokerNames := make(map[string]string)
	brokersResp, err := client.RuntimeBrokers().List(ctx, nil)
	if err == nil {
		for _, b := range brokersResp.Brokers {
			brokerNames[b.ID] = b.Name
		}
	}

	fmt.Printf("%-36s  %-20s  %-10s  %-20s  %s\n", "ID", "NAME", "AGENTS", "DEFAULT BROKER", "GIT REMOTE")
	fmt.Printf("%-36s  %-20s  %-10s  %-20s  %s\n", "------------------------------------", "--------------------", "----------", "--------------------", "----------")
	for _, g := range pageRes.Items {
		gitRemote := g.GitRemote
		if len(gitRemote) > 40 {
			gitRemote = gitRemote[:37] + "..."
		}
		brokerDisplay := g.DefaultRuntimeBrokerID
		if name, ok := brokerNames[g.DefaultRuntimeBrokerID]; ok {
			brokerDisplay = name
		}
		fmt.Printf("%-36s  %-20s  %-10d  %-20s  %s\n", g.ID, truncate(g.Name, 20), g.AgentCount, truncate(brokerDisplay, 20), gitRemote)
	}

	printListTruncationNotice(os.Stderr, len(pageRes.Items), pageRes.TotalCount, pageRes.Truncated, "projects", "limit", "all")
	return nil
}

func runHubProjectsInfo(cmd *cobra.Command, args []string) error {

	projectName, client, uat, err := hubProjectsTarget(args)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	project, err := resolveProjectNameOrID(ctx, client, projectName, uat)
	if err != nil {
		return err
	}

	// Get providers for this project
	providersResp, err := client.Projects().ListProviders(ctx, project.ID)
	if err != nil {
		// Non-fatal: we can still show project info without providers
		util.Debugf("Failed to get providers: %v", err)
	}

	if isJSONOutput() {
		// Note: this top-level "agentCount" is the project's own agent
		// count. It is a different quantity from "agentCount" inside each
		// entry of "providers" below, which is the broker-wide active
		// reservation count (ptone/scion#2161; see
		// hubclient.ProjectProvider.AgentCount).
		output := map[string]interface{}{
			"id":         project.ID,
			"name":       project.Name,
			"slug":       project.Slug,
			"gitRemote":  project.GitRemote,
			"agentCount": project.AgentCount,
			"created":    project.Created,
			"updated":    project.Updated,
			"createdBy":  project.CreatedBy,
			"ownerId":    project.OwnerID, // TODO: resolve to user display name when available
		}
		if project.DefaultRuntimeBrokerID != "" {
			output["defaultRuntimeBrokerId"] = project.DefaultRuntimeBrokerID
		}
		if len(project.Labels) > 0 {
			output["labels"] = project.Labels
		}
		if providersResp != nil && len(providersResp.Providers) > 0 {
			output["providers"] = providersResp.Providers
		}
		return outputJSON(output)
	}

	// Text output
	fmt.Println("Project Information")
	fmt.Println("===================")
	fmt.Printf("ID:          %s\n", project.ID)
	fmt.Printf("Name:        %s\n", project.Name)
	fmt.Printf("Slug:        %s\n", project.Slug)
	if project.GitRemote != "" {
		fmt.Printf("Git Remote:  %s\n", project.GitRemote)
	}
	fmt.Printf("Agents:      %d\n", project.AgentCount)
	fmt.Printf("Created:     %s\n", clitime.Format(project.Created, clitime.Full))
	if !project.Updated.IsZero() && project.Updated != project.Created {
		fmt.Printf("Updated:     %s\n", clitime.Format(project.Updated, clitime.Full))
	}
	// TODO: Resolve owner ID to display name when user lookup is available
	if project.OwnerID != "" {
		fmt.Printf("Owner:       %s (TODO: resolve to display name)\n", project.OwnerID)
	}

	// Show providers
	if providersResp != nil && len(providersResp.Providers) > 0 {
		fmt.Println()
		fmt.Println("Broker Providers")
		fmt.Println("----------------")
		for _, p := range providersResp.Providers {
			statusIndicator := ""
			if p.Status == "online" {
				statusIndicator = "[online]"
			} else {
				statusIndicator = fmt.Sprintf("[%s]", p.Status)
			}
			defaultIndicator := ""
			if p.BrokerID == project.DefaultRuntimeBrokerID {
				defaultIndicator = " (default)"
			}
			capacityIndicator := providerCapacityIndicator(p)
			if p.LocalPath != "" {
				fmt.Printf("  - %s %s%s%s\n    Path: %s\n", p.BrokerName, statusIndicator, defaultIndicator, capacityIndicator, p.LocalPath)
			} else {
				fmt.Printf("  - %s %s%s%s\n", p.BrokerName, statusIndicator, defaultIndicator, capacityIndicator)
			}
		}
	} else {
		fmt.Println()
		fmt.Println("Broker Providers: none")
	}

	return nil
}

// formatProviderCapacity renders a provider's broker capacity as
// "count/limit" (e.g. "12/12"), just the count when the broker is unlimited
// (e.g. "5"), or "-" when the hub reports no capacity for this provider (no
// quota enforcement or limit definition, resolution failed, or an older hub
// that does not send the fields) (ptone/scion#2161). AgentCount nil means
// capacity resolution failed or was unavailable; AgentLimit nil (with
// AgentCount set) means the broker has no effective agent limit. AgentCount
// here is broker-wide (see hubclient.ProjectProvider.AgentCount) and, on an
// unlimited broker, may lag up to the reconcile interval — it is not the
// project's own agent count.
//
// When AgentLimitSource is "not_enforced" (Amendment A1: the P1b enforcement
// switch is off), " (not enforced)" is appended after the count/limit, e.g.
// "7/30 (not enforced)" — AgentLimit is still shown, since it is the real
// resolved cap, but the suffix makes clear it is not currently rejecting
// creates.
func formatProviderCapacity(p hubclient.ProjectProvider) string {
	if p.AgentCount == nil {
		return "-"
	}
	var capacity string
	if p.AgentLimit != nil {
		capacity = fmt.Sprintf("%d/%d", *p.AgentCount, *p.AgentLimit)
	} else {
		capacity = fmt.Sprintf("%d", *p.AgentCount)
	}
	if p.AgentLimitSource == "not_enforced" {
		capacity += " (not enforced)"
	}
	return capacity
}

// providerCapacityIndicator renders the parenthesized, labeled suffix shown
// after a provider's status in `scion hub projects info` text output, e.g.
// " (agents: 12/12)". Labeled so the number isn't mistaken for something
// else next to the status and default indicators (ptone/scion#2161): a bare
// "(12/12)" or "(-)" doesn't say what it measures.
func providerCapacityIndicator(p hubclient.ProjectProvider) string {
	return fmt.Sprintf(" (agents: %s)", formatProviderCapacity(p))
}

// hubProjectsTarget resolves the project named by args (or the current
// project) and a hub client for 'hub projects info' and 'delete'. With a
// hub profile the project must be named: no local project is resolved and
// no local settings are read.
func hubProjectsTarget(args []string) (string, hubclient.Client, bool, error) {
	if hubProfileSelected() {
		if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
			return "", nil, false, errors.New("with a hub profile, name the project on the target hub (its name or id): the current directory's project is not used")
		}
		// A hub profile mints its own tokens; it never sends a user
		// access token.
		client, err := openHubProfileClient()
		if err != nil {
			return "", nil, false, err
		}
		return args[0], client, false, nil
	}

	// Resolve project path to find project settings
	gp := projectPath
	if gp == "" && globalMode {
		gp = "global"
	}

	resolvedPath, isGlobal, err := config.ResolveProjectPath(gp)
	if err != nil {
		return "", nil, false, fmt.Errorf("failed to resolve project path: %w", err)
	}

	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return "", nil, false, fmt.Errorf("failed to load settings: %w", err)
	}

	// Determine project name from args or current project
	var projectName string
	if len(args) > 0 {
		projectName = args[0]
	} else {
		// Use current project name
		if isGlobal {
			projectName = "global"
		} else {
			gitRemote := util.GetGitRemote()
			if gitRemote != "" {
				projectName = util.ExtractRepoName(gitRemote)
			} else {
				projectName = config.GetProjectName(resolvedPath)
			}
		}
	}

	client, uat, err := getHubClientUAT(settings)
	if err != nil {
		return "", nil, false, err
	}
	return projectName, client, uat, nil
}

func runHubProjectsDelete(cmd *cobra.Command, args []string) error {
	projectName, client, uat, err := hubProjectsTarget(args)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Find the project by name or ID, exactly as `hub projects info` does.
	project, err := resolveProjectNameOrID(ctx, client, projectName, uat)
	if err != nil {
		return err
	}

	// Get providers for display in confirmation
	providersResp, err := client.Projects().ListProviders(ctx, project.ID)
	if err != nil {
		util.Debugf("Failed to get providers: %v", err)
	}

	// Show confirmation prompt
	if !hubsync.ShowProjectDeletePrompt(project.Name, project.AgentCount, providersResp, hubProjectsDeleteForce, autoConfirm) {
		return fmt.Errorf("deletion cancelled")
	}

	// Delete the project. Without --force the hub refuses while agents
	// remain (409 conflict listing them).
	if err := client.Projects().Delete(ctx, project.ID, &hubclient.DeleteProjectOptions{Force: hubProjectsDeleteForce}); err != nil {
		if msg, details, ok := projectHasAgentsMessage(err); ok {
			if isJSONOutput() {
				resDetails := map[string]interface{}{
					"projectId":   project.ID,
					"projectName": project.Name,
					"agents":      details["agents"],
					"truncated":   details["truncated"],
				}
				if docsURL, _ := details["placementDocsUrl"].(string); docsURL != "" {
					resDetails["placementDocsUrl"] = docsURL
				}
				return outputJSONResult(ActionResult{
					Status:  "error",
					Command: "hub projects delete",
					Message: msg,
					Details: resDetails,
				}, true, msg)
			}
			return errors.New(msg)
		}
		return fmt.Errorf("failed to delete project: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "hub projects delete",
			Message: fmt.Sprintf("Project '%s' deleted successfully.", project.Name),
			Details: map[string]interface{}{
				"projectId":   project.ID,
				"projectName": project.Name,
				"agentCount":  project.AgentCount,
			},
		})
	}

	fmt.Printf("Project '%s' deleted successfully.\n", project.Name)
	if project.AgentCount > 0 {
		fmt.Printf("Deleted %d agent(s).\n", project.AgentCount)
	}
	if providersResp != nil && len(providersResp.Providers) > 0 {
		fmt.Printf("Removed %d broker provider association(s).\n", len(providersResp.Providers))
	}

	return nil
}

func runHubProjectCreate(cmd *cobra.Command, args []string) error {

	if len(args) == 0 {
		return runHubProjectCreateHubManaged()
	}

	// Git remotes never need a query or fragment, and either can carry a
	// token; drop them before the URL is used, sent or stored.
	gitURL, ok := util.CutQueryAndFragment(args[0])
	if !ok {
		// A '?' or '#' inside the userinfo; do not echo the URL.
		return newUsageError("invalid git URL: remove the username, password or token from the URL ('@' is allowed only in an ssh or scp-style login)")
	}

	// Validate URL format. The URL is not echoed: it may carry credentials.
	if !util.IsGitURL(gitURL) {
		return newUsageError("invalid git URL\n\nAccepted formats:\n  https://github.com/org/repo.git\n  git@github.com:org/repo.git\n  ssh://git@github.com/org/repo")
	}

	normalized := util.NormalizeGitRemote(gitURL)
	if strings.Contains(normalized, "@") {
		// NormalizeGitRemote drops ordinary userinfo; an '@' left over means a
		// password or an extra '@' in scp form. The hub refuses it too, so do
		// not send it (and do not echo the URL).
		return newUsageError("invalid git URL: remove the username, password or token from the URL ('@' is allowed only in an ssh or scp-style login)")
	}

	// Display name
	org, repo := util.ExtractOrgRepo(gitURL)
	displayName := hubProjectCreateName
	if displayName == "" {
		displayName = repo
	}

	// Derive slug: prefer explicit --slug, then --name, then org-repo
	slug := hubProjectCreateSlug
	if slug == "" {
		slugBase := displayName
		if hubProjectCreateName == "" {
			slugBase = org + "-" + repo
		}
		if hubProjectCreateBranch != "" {
			slugBase += "-" + hubProjectCreateBranch
		}
		slug = api.Slugify(slugBase)
	}

	// Detect default branch
	defaultBranch := hubProjectCreateBranch
	if defaultBranch == "" {
		// Probe over HTTPS, the same URL the clone-url label records below:
		// an HTTPS ls-remote cannot hit an SSH host-key or passphrase prompt
		// (HTTPS credential prompts are still possible; ptone/scion#3411),
		// and a failed probe only falls back to "main".
		cloneURL := util.ToHTTPSCloneURL(gitURL)
		defaultBranch = detectDefaultBranch(cloneURL)
		if defaultBranch == "" {
			defaultBranch = "main"
		}
	}

	_, client, err := loadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Check for existing projects with the same git remote.
	existing, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
		GitRemote: normalized,
	})
	if err != nil {
		return fmt.Errorf("failed to check existing projects: %w", err)
	}

	if len(existing.Projects) > 0 {
		// Build matches for the prompt and compute next serial slug.
		matches := make([]hubsync.ProjectMatch, len(existing.Projects))
		for i, g := range existing.Projects {
			matches[i] = hubsync.ProjectMatch{
				ID:        g.ID,
				Name:      g.Name,
				Slug:      g.Slug,
				GitRemote: g.GitRemote,
			}
		}
		nextSlug := hubsync.NextSlugFromMatches(slug, matches)
		if nextSlug != "" {
			slug = nextSlug
		}

		if !isJSONOutput() {
			fmt.Printf("\nThis git remote already has %d project(s) on the Hub:\n\n", len(existing.Projects))
			for _, g := range existing.Projects {
				fmt.Printf("  - %s (slug: %s, ID: %s)\n", g.Name, g.Slug, g.ID)
			}
			fmt.Printf("\nA new project will be created as '%s' (slug: %s).\n", displayName, slug)

			if !autoConfirm {
				if nonInteractive {
					return fmt.Errorf("cannot create duplicate project in non-interactive mode without --yes")
				}
				if !hubsync.ConfirmAction("Continue?", true, autoConfirm) {
					fmt.Println("Cancelled.")
					return nil
				}
			}
		}
	}

	// Validate custom slug uniqueness. When --slug is provided explicitly,
	// check if it's already taken before sending to the server.
	if hubProjectCreateSlug != "" {
		slugCheck, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Slug: hubProjectCreateSlug,
		})
		if err != nil {
			return fmt.Errorf("failed to validate slug: %w", err)
		}
		if slugCheck != nil && len(slugCheck.Projects) > 0 {
			return fmt.Errorf("slug %q is already in use by project %q (ID: %s)", hubProjectCreateSlug, slugCheck.Projects[0].Name, slugCheck.Projects[0].ID)
		}
	}

	// Create project on the hub (server assigns ID).
	//
	// The clone-url label is always https, whatever scheme the remote uses
	// (ptone/scion#2862). Agents and shared-workspace init clone from it
	// with the hub/broker token, and token auth only works over HTTPS: the
	// host-scoped credential helper supplies the token for https URLs only, and
	// the broker's git credential helper supplies GITHUB_TOKEN for HTTP(S)
	// clones only (see hubCloneTransportNote). An ssh:// or git:// label
	// would clone without credentials, or stall on an SSH host-key prompt.
	// This matches the other writers of the label: the web create form and
	// pkg/hub/project_clone.go.
	project, err := client.Projects().Create(ctx, &hubclient.CreateProjectRequest{
		Name:          displayName,
		Slug:          slug,
		GitRemote:     normalized,
		WorkspaceMode: hubProjectCreateMode,
		Labels:        hubProjectGitSourceLabels(gitURL, defaultBranch),
	})
	if err != nil {
		return fmt.Errorf("failed to create project: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(map[string]interface{}{
			"id":            project.ID,
			"slug":          project.Slug,
			"name":          project.Name,
			"gitRemote":     project.GitRemote,
			"branch":        defaultBranch,
			"workspaceMode": project.Labels[store.LabelWorkspaceMode],
		})
	}

	fmt.Printf("Project created:\n")
	fmt.Printf("  ID:     %s\n", project.ID)
	fmt.Printf("  Slug:   %s\n", project.Slug)
	fmt.Printf("  Name:   %s\n", project.Name)
	fmt.Printf("  Remote: %s\n", project.GitRemote)
	fmt.Printf("  Branch: %s\n", defaultBranch)
	if mode := project.Labels[store.LabelWorkspaceMode]; mode != "" {
		fmt.Printf("  Workspace mode: %s\n", mode)
	}
	fmt.Printf("\nNext steps:\n")
	fmt.Printf("  1. Set git credentials:\n")
	fmt.Printf("     scion hub secret set GITHUB_TOKEN --project %s <your-pat>\n\n", project.Slug)
	fmt.Printf("  2. Start an agent:\n")
	fmt.Printf("     scion start my-agent --project %s \"your task\"\n", project.Slug)

	return nil
}

// runHubProjectCreateHubManaged creates a hub-managed (non-git) project. It
// requires --name, rejects --branch, and skips the git-remote duplicate check
// and default-branch detection. --workspace-mode is passed through for the
// Hub to validate (e.g. worktree-per-agent without git is a 400).
func runHubProjectCreateHubManaged() error {
	if strings.TrimSpace(hubProjectCreateName) == "" {
		return newUsageError("--name is required when creating a project without a git URL")
	}
	if hubProjectCreateBranch != "" {
		return newUsageError("--branch requires a git URL; hub-managed projects have no git branch")
	}

	displayName := strings.TrimSpace(hubProjectCreateName)
	slug := hubProjectCreateSlug
	if slug == "" {
		slug = api.Slugify(displayName)
	}

	_, client, err := loadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if hubProjectCreateSlug != "" {
		slugCheck, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Slug: hubProjectCreateSlug,
		})
		if err != nil {
			return fmt.Errorf("failed to validate slug: %w", err)
		}
		if slugCheck != nil && len(slugCheck.Projects) > 0 {
			return fmt.Errorf("slug %q is already in use by project %q (ID: %s)", hubProjectCreateSlug, slugCheck.Projects[0].Name, slugCheck.Projects[0].ID)
		}
	}

	project, err := client.Projects().Create(ctx, &hubclient.CreateProjectRequest{
		Name:          displayName,
		Slug:          slug,
		WorkspaceMode: hubProjectCreateMode,
	})
	if err != nil {
		return fmt.Errorf("failed to create project: %w", err)
	}

	mode := project.Labels[store.LabelWorkspaceMode]
	if isJSONOutput() {
		return outputJSON(map[string]interface{}{
			"id":            project.ID,
			"slug":          project.Slug,
			"name":          project.Name,
			"workspaceMode": mode,
		})
	}

	fmt.Printf("Project created:\n")
	fmt.Printf("  ID:     %s\n", project.ID)
	fmt.Printf("  Slug:   %s\n", project.Slug)
	fmt.Printf("  Name:   %s\n", project.Name)
	switch mode {
	case store.WorkspaceModePerAgent:
		fmt.Printf("  Workspace mode: per-agent (each agent starts in an empty private directory)\n")
	case "":
		fmt.Printf("  Workspace mode: shared\n")
	default:
		fmt.Printf("  Workspace mode: %s\n", mode)
	}
	fmt.Printf("\nNext steps:\n")
	fmt.Printf("  Start an agent:\n")
	fmt.Printf("     scion start my-agent --project %s \"your task\"\n", project.Slug)

	return nil
}

// defaultBranchProbeTimeout bounds the default-branch probe so an
// unreachable remote falls back to the default instead of hanging. It is a
// variable only so tests can shorten it.
var defaultBranchProbeTimeout = 10 * time.Second

// defaultBranchProbeWaitDelay bounds how long the probe waits for its output
// pipes to close after the context kills git. Without it, a stalled
// git-remote-https child that inherited stderr keeps the pipe open and
// Output() blocks until that child exits, defeating the timeout.
const defaultBranchProbeWaitDelay = 1 * time.Second

// defaultBranchProbeCmd builds the `git ls-remote --symref` command used by
// detectDefaultBranch. GIT_TERMINAL_PROMPT=0 stops git from blocking on an
// interactive credential prompt when no credential helper can answer.
func defaultBranchProbeCmd(ctx context.Context, cloneURL string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "--symref", cloneURL, "HEAD")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = defaultBranchProbeWaitDelay
	return cmd
}

// detectDefaultBranch probes a git remote to detect its default branch.
// Returns the branch name or empty string on failure.
func detectDefaultBranch(cloneURL string) string {
	ctx, cancel := context.WithTimeout(context.Background(), defaultBranchProbeTimeout)
	defer cancel()
	output, err := defaultBranchProbeCmd(ctx, cloneURL).Output()
	if err != nil {
		return ""
	}
	return parseDefaultBranch(string(output))
}

// parseDefaultBranch extracts the default branch name from `git ls-remote --symref` output.
// The expected format is: "ref: refs/heads/<branch>\tHEAD"
// Returns the branch name or empty string if not found.
func parseDefaultBranch(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "ref: refs/heads/") && strings.Contains(line, "\tHEAD") {
			branch := strings.TrimPrefix(line, "ref: refs/heads/")
			branch = strings.TrimSuffix(branch, "\tHEAD")
			return strings.TrimSpace(branch)
		}
	}
	return ""
}

// findProjectByName finds a project by name (case-insensitive) and returns it.
// Returns an error if not found or multiple matches are found. uat reports
// that client sends a user access token: then a lookup that finds nothing
// returns hubsync.ScopedTokenProjectLookupEmptyError, which reads the same
// whether or not the project exists.
func findProjectByName(ctx context.Context, client hubclient.Client, name string, uat bool) (*hubclient.Project, error) {
	resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
		Name: name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to search for project: %w", err)
	}

	if len(resp.Projects) == 0 {
		if uat {
			return nil, hubsync.ScopedTokenProjectLookupEmptyError(name)
		}
		return nil, fmt.Errorf("project '%s' not found", name)
	}

	if len(resp.Projects) > 1 {
		fmt.Printf("Multiple projects found with name '%s':\n", name)
		for _, g := range resp.Projects {
			fmt.Printf("  - %s (ID: %s)\n", g.Name, g.ID)
		}
		return nil, fmt.Errorf("ambiguous project name - please use the project ID instead")
	}

	return &resp.Projects[0], nil
}

// resolveProjectNameOrID resolves the project argument of `scion hub
// projects info` and `scion hub projects delete`, so both commands pick the
// same project for the same argument. A UUID-shaped value (as returned by
// the REST API) goes through the shared ID-first resolver, which looks the
// project up by ID and falls back to an exact slug or case-insensitive name
// match of the same string (ptone/scion#3772, ptone/scion#3792). Any other
// value keeps the existing name lookup unchanged. uat is as for
// findProjectByName.
func resolveProjectNameOrID(ctx context.Context, client hubclient.Client, arg string, uat bool) (*hubclient.Project, error) {
	// An empty or blank argument is never a valid project; an empty one
	// would also list every project instead of looking one up.
	if strings.TrimSpace(arg) == "" {
		return nil, fmt.Errorf("project name or ID must not be empty")
	}
	if isUUIDLike(arg) {
		return resolveProjectByNameOrID(ctx, client, arg, uat)
	}
	return findProjectByName(ctx, client, arg, uat)
}

// valueOrDefault returns value if non-empty, otherwise returns the default.
func valueOrDefault(value, defaultVal string) string {
	if value == "" {
		return defaultVal
	}
	return value
}

func runHubBrokers(cmd *cobra.Command, args []string) error {
	if err := validateListLimitFlags(cmd, hubBrokersLimit, hubBrokersAll, "limit", "all"); err != nil {
		return err
	}

	_, client, err := loadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := listRequestContext(cmdContext(cmd), hubBrokersAll)
	defer cancel()

	pageRes, err := fetchListPages(ctx, hubBrokersLimit, hubBrokersAll, 200, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.RuntimeBroker, string, int, error) {
		resp, err := client.RuntimeBrokers().List(ctx, &hubclient.ListBrokersOptions{
			Page: apiclient.PageOptions{
				Limit:  pageLimit,
				Cursor: cursor,
			},
		})
		if err != nil {
			return nil, "", 0, err
		}
		return resp.Brokers, resp.Page.NextCursor, resp.Page.TotalCount, nil
	})
	if err != nil {
		return fmt.Errorf("failed to list brokers: %w", err)
	}

	if isJSONOutput() {
		out := struct {
			Brokers   []hubclient.RuntimeBroker `json:"brokers"`
			Total     int                       `json:"total"`
			Truncated bool                      `json:"truncated"`
		}{
			Brokers:   pageRes.Items,
			Total:     pageRes.TotalCount,
			Truncated: pageRes.Truncated,
		}
		if err := outputJSON(out); err != nil {
			return err
		}
		printListTruncationNotice(os.Stderr, len(pageRes.Items), pageRes.TotalCount, pageRes.Truncated, "runtime brokers", "limit", "all")
		return nil
	}

	if len(pageRes.Items) == 0 {
		fmt.Println("No runtime brokers found")
		return nil
	}

	fmt.Printf("%-36s  %-20s  %-34s  %-10s  %-12s  %s\n", "ID", "NAME", "TARGET", "STATUS", "AUTO-PROVIDE", "LAST SEEN")
	fmt.Printf("%-36s  %-20s  %-34s  %-10s  %-12s  %s\n", "------------------------------------", "--------------------", "----------------------------------", "----------", "------------", "---------------")
	for _, h := range pageRes.Items {
		lastSeen := "-"
		if !h.LastHeartbeat.IsZero() {
			lastSeen = clitime.Ago(h.LastHeartbeat)
		}
		autoProvide := "no"
		if h.AutoProvide {
			autoProvide = "yes"
		}
		target := truncateRunes(formatBrokerTargetCell(h), 34, true)
		fmt.Printf("%-36s  %-20s  %-34s  %-10s  %-12s  %s\n", h.ID, truncate(h.Name, 20), target, h.Status, autoProvide, lastSeen)
	}

	printListTruncationNotice(os.Stderr, len(pageRes.Items), pageRes.TotalCount, pageRes.Truncated, "runtime brokers", "limit", "all")
	return nil
}

func runHubBrokersInfo(cmd *cobra.Command, args []string) error {

	// Resolve project path to find project settings
	resolvedPath, _, err := config.ResolveProjectPath(projectPath)
	if err != nil {
		return fmt.Errorf("failed to resolve project path: %w", err)
	}

	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	// Determine broker ID from args or current host's broker
	var brokerNameOrID string
	if len(args) > 0 {
		brokerNameOrID = args[0]
	} else {
		// Try to get the current host's broker ID
		brokerNameOrID = getCurrentHostBrokerID(settings)
		if brokerNameOrID == "" {
			return fmt.Errorf("no broker name provided and this host is not registered as a broker.\n\nUsage: scion hub brokers info [broker-name]")
		}
	}

	client, err := getHubClient(settings)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Find the broker by name or ID
	broker, err := resolveBrokerByNameOrID(ctx, client, brokerNameOrID)
	if err != nil {
		return err
	}

	if err := populateBrokerProjects(ctx, client, broker); err != nil {
		return err
	}

	if isJSONOutput() {
		return outputJSON(brokerInfoJSON(broker))
	}

	// Text output
	fmt.Println("Broker Information")
	fmt.Println("==================")
	fmt.Printf("ID:          %s\n", broker.ID)
	fmt.Printf("Name:        %s\n", broker.Name)
	if broker.Slug != "" && broker.Slug != broker.Name {
		fmt.Printf("Slug:        %s\n", broker.Slug)
	}
	fmt.Printf("Status:      %s\n", valueOrDefault(broker.Status, "unknown"))
	if broker.ConnectionState != "" {
		fmt.Printf("Connection:  %s\n", broker.ConnectionState)
	}
	if broker.Version != "" {
		fmt.Printf("Version:     %s\n", broker.Version)
	}
	if !broker.LastHeartbeat.IsZero() {
		fmt.Printf("Last Seen:   %s (%s)\n", clitime.Ago(broker.LastHeartbeat), clitime.Format(broker.LastHeartbeat, clitime.Full))
	}
	if broker.Endpoint != "" {
		fmt.Printf("Endpoint:    %s\n", broker.Endpoint)
	}
	fmt.Printf("Auto-Provide: %v\n", broker.AutoProvide)
	fmt.Printf("Created:     %s\n", clitime.Format(broker.Created, clitime.Full))
	if !broker.Updated.IsZero() && broker.Updated != broker.Created {
		fmt.Printf("Updated:     %s\n", clitime.Format(broker.Updated, clitime.Full))
	}

	// Show capabilities
	if broker.Capabilities != nil {
		fmt.Println()
		fmt.Println("Capabilities")
		fmt.Println("------------")
		fmt.Printf("Web PTY:     %v\n", broker.Capabilities.WebPTY)
		fmt.Printf("Sync:        %v\n", broker.Capabilities.Sync)
		fmt.Printf("Attach:      %v\n", broker.Capabilities.Attach)
	}

	// Show profiles
	if len(broker.Profiles) > 0 {
		fmt.Println()
		fmt.Println("Profiles")
		fmt.Println("--------")
		for _, p := range broker.Profiles {
			availStr := "available"
			if !p.Available {
				availStr = "unavailable"
			}
			if p.Context != "" || p.Namespace != "" {
				details := ""
				if p.Context != "" {
					details = fmt.Sprintf("context: %s", p.Context)
				}
				if p.Namespace != "" {
					if details != "" {
						details += ", "
					}
					details += fmt.Sprintf("namespace: %s", p.Namespace)
				}
				fmt.Printf("  - %s (%s) [%s] %s\n", p.Name, p.Type, availStr, details)
			} else {
				fmt.Printf("  - %s (%s) [%s]\n", p.Name, p.Type, availStr)
			}
		}
	} else if broker.RuntimeTarget != nil {
		// A flat Runtime Broker has no profiles: it serves one runtime
		// target and shows what its instance reported.
		fmt.Println()
		writeRuntimeTargetSections(os.Stdout, broker.RuntimeTarget, broker.RuntimeTargetPresentation, broker.RuntimeTargetPresentationObservedAt)
	} else {
		fmt.Println()
		fmt.Println("Profiles: none")
	}

	// Show projects
	if len(broker.Projects) > 0 {
		fmt.Println()
		fmt.Println("Projects")
		fmt.Println("--------")
		for _, g := range broker.Projects {
			fmt.Printf("  - %s (%d agents)\n", valueOrDefault(g.ProjectName, g.ProjectID), g.AgentCount)
		}
	} else {
		fmt.Println()
		fmt.Println("Projects: none")
	}

	return nil
}

// brokerInfoJSON is the `hub brokers info --json` document. A flat Runtime
// Broker's reported presentation and its observation time are included as
// the Hub returns them.
func brokerInfoJSON(broker *hubclient.RuntimeBroker) map[string]interface{} {
	output := map[string]interface{}{
		"id":              broker.ID,
		"name":            broker.Name,
		"slug":            broker.Slug,
		"version":         broker.Version,
		"status":          broker.Status,
		"connectionState": broker.ConnectionState,
		"autoProvide":     broker.AutoProvide,
		"created":         broker.Created,
		"updated":         broker.Updated,
	}
	if !broker.LastHeartbeat.IsZero() {
		output["lastHeartbeat"] = broker.LastHeartbeat
	}
	if broker.Endpoint != "" {
		output["endpoint"] = broker.Endpoint
	}
	if broker.CreatedBy != "" {
		output["createdBy"] = broker.CreatedBy
	}
	if broker.Capabilities != nil {
		output["capabilities"] = broker.Capabilities
	}
	if len(broker.Profiles) > 0 {
		output["profiles"] = broker.Profiles
	}
	if len(broker.Projects) > 0 {
		output["projects"] = broker.Projects
	}
	if len(broker.Labels) > 0 {
		output["labels"] = broker.Labels
	}
	if len(broker.Annotations) > 0 {
		output["annotations"] = broker.Annotations
	}
	if broker.RuntimeTargetPresentation != nil {
		output["runtimeTargetPresentation"] = broker.RuntimeTargetPresentation
	}
	if broker.RuntimeTargetPresentationObservedAt != nil {
		output["runtimeTargetPresentationObservedAt"] = broker.RuntimeTargetPresentationObservedAt
	}
	return output
}

// populateBrokerProjects fetches the projects a broker serves from
// GET /api/v1/runtime-brokers/{id}/projects, since broker get and list
// responses never populate RuntimeBroker.Projects.
func populateBrokerProjects(ctx context.Context, client hubclient.Client, broker *hubclient.RuntimeBroker) error {
	projectsResp, err := client.RuntimeBrokers().ListProjects(ctx, broker.ID)
	if err != nil {
		return fmt.Errorf("failed to list broker projects: %w", err)
	}
	if projectsResp != nil {
		broker.Projects = projectsResp.Projects
	}
	return nil
}

func runHubBrokersDelete(cmd *cobra.Command, args []string) error {
	// Broker name is required for delete
	if len(args) == 0 {
		return newUsageError("broker name or ID is required.\n\nUsage: scion hub brokers delete <broker-name>")
	}

	brokerNameOrID := args[0]

	_, client, err := loadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Find the broker by name or ID
	broker, err := resolveBrokerByNameOrID(ctx, client, brokerNameOrID)
	if err != nil {
		return err
	}

	// Fail before prompting or deleting on error (same broker.read permission
	// as Get) rather than silently omitting the project warning or reporting
	// 0 projectsRemoved.
	if err := populateBrokerProjects(ctx, client, broker); err != nil {
		return err
	}

	// Extract project names for the confirmation prompt
	projectNames := make([]string, len(broker.Projects))
	for i, g := range broker.Projects {
		projectNames[i] = valueOrDefault(g.ProjectName, g.ProjectID)
	}

	// Show confirmation prompt
	if !hubsync.ShowBrokerDeletePrompt(broker.Name, projectNames, autoConfirm) {
		return fmt.Errorf("deletion cancelled")
	}

	// Delete the broker
	if err := client.RuntimeBrokers().Delete(ctx, broker.ID); err != nil {
		return fmt.Errorf("failed to delete broker: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "hub brokers delete",
			Message: fmt.Sprintf("Broker '%s' deleted successfully.", broker.Name),
			Details: map[string]interface{}{
				"brokerId":        broker.ID,
				"brokerName":      broker.Name,
				"projectsRemoved": len(broker.Projects),
			},
		})
	}

	fmt.Printf("Broker '%s' deleted successfully.\n", broker.Name)
	if len(broker.Projects) > 0 {
		fmt.Printf("Removed from %d project(s).\n", len(broker.Projects))
	}

	return nil
}

// getCurrentHostBrokerID returns the broker ID for the current host, if registered.
// Checks broker credentials first, then falls back to global settings.
func getCurrentHostBrokerID(settings *config.Settings) string {
	// Check broker credentials first
	credStore := brokercredentials.NewStore("")
	creds, err := credStore.Load()
	if err == nil && creds != nil && creds.BrokerID != "" {
		return creds.BrokerID
	}

	// Check global settings
	globalDir, err := config.GetGlobalDir()
	if err == nil {
		globalSettings, err := config.LoadSettings(globalDir)
		if err == nil && globalSettings.Hub != nil && globalSettings.Hub.BrokerID != "" {
			return globalSettings.Hub.BrokerID
		}
	}

	// Check current settings
	if settings.Hub != nil && settings.Hub.BrokerID != "" {
		return settings.Hub.BrokerID
	}

	return ""
}

func valueOrNone(s string) string {
	if s == "" {
		return "(not configured)"
	}
	return s
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

// errHubEnableRemoved is returned by the removed 'scion hub enable'.
var errHubEnableRemoved = errors.New("'scion hub enable' is no longer needed: the selected hub is used automatically; add one with 'scion hub add <name> <url>', start a local hub with 'scion server start', or pick one with 'scion use --hub <name>'")

// errHubDisableRemoved is returned by the removed 'scion hub disable'.
var errHubDisableRemoved = errors.New("'scion hub disable' was removed: local-only mode no longer exists; stop the local server with 'scion server stop'")

func runHubEnable(cmd *cobra.Command, args []string) error {
	return errHubEnableRemoved
}

func runHubDisable(cmd *cobra.Command, args []string) error {
	return errHubDisableRemoved
}

func runHubLink(cmd *cobra.Command, args []string) error {
	// Resolve project path
	gp := projectPath
	if gp == "" && globalMode {
		gp = "global"
	}

	resolvedPath, isGlobal, err := config.ResolveProjectPath(gp)
	if err != nil {
		return fmt.Errorf("failed to resolve project path: %w", err)
	}
	// Do not link the global project from a git repository that is not a
	// scion project.
	if err := hubsync.RefuseGlobalFallbackLink(isGlobal, gp != ""); err != nil {
		return err
	}

	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	endpoint := invocationHubEndpoint()
	if endpoint == "" {
		return errHubLinkNoEndpoint
	}

	// Get project name for display
	var projectName string
	if isGlobal {
		projectName = "global"
	} else {
		gitRemote := util.GetGitRemote()
		if gitRemote != "" {
			projectName = util.ExtractRepoName(gitRemote)
		} else {
			projectName = config.GetProjectName(resolvedPath)
		}
	}

	// Show confirmation prompt. On the local workstation hub the link is
	// not visible to anyone else, so it needs no confirmation (the same rule
	// as the auto-link in hubsync.EnsureHubReady); remote hubs keep it.
	if isLocalWorkstationEndpoint(endpoint) {
		fmt.Fprintf(os.Stderr, "Linking project '%s' to the local hub at %s\n", projectName, config.RedactURL(endpoint))
	} else if !hubsync.ShowProjectLinkPrompt(projectName, endpoint, autoConfirm) {
		return fmt.Errorf("linking cancelled")
	}

	// Verify authentication before proceeding
	authInfo := getAuthInfo(settings, endpoint)
	if authInfo.MethodType == "none" {
		return fmt.Errorf("not authenticated to Hub at %s\n\nPlease log in first:\n  scion hub auth login", config.RedactURL(endpoint))
	}

	// Create Hub client
	client, err := getHubClient(settings)
	if err != nil {
		return fmt.Errorf("failed to create Hub client: %w", err)
	}

	// Check Hub connectivity
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := client.Health(ctx); err != nil {
		if isLocalWorkstationEndpoint(endpoint) {
			return &hubsync.LocalServerNotRunningError{Endpoint: endpoint, Err: err}
		}
		return fmt.Errorf("hub at %s is not responding: %w", config.RedactURL(endpoint), err)
	}

	// Ensure project_id exists and, for project .scion directories, validate
	// any existing .scion/project-id strictly before proceeding.
	projectID := settings.ProjectID
	if projectUsesProjectIDFile(resolvedPath, isGlobal) {
		markerID, err := config.ReadProjectIDStrict(resolvedPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to read project-id: %w", err)
		}
		if markerID != "" {
			projectID = markerID
		}
	}
	if projectID == "" {
		projectID = config.GenerateProjectID()
		if err := syncProjectIDFile(resolvedPath, isGlobal, projectID); err != nil {
			return err
		}
		if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigProjectIDKey, projectID, isGlobal); err != nil {
			return fmt.Errorf("failed to save project_id: %w", err)
		}
	}

	// Check if project already exists on Hub.
	// Read this project's own settings in isolation (without global merge) to
	// determine whether hub.projectId was explicitly set for THIS project, rather
	// than inherited from global settings via the koanf merge chain.
	loadOwn := config.LoadProjectSettingsFromDir
	ownSettingsDir := resolvedPath
	if isGlobal {
		loadOwn = config.LoadSettingsFromDir
	} else {
		ownSettingsDir = config.GetProjectConfigDir(resolvedPath)
	}
	localSettings, _ := loadOwn(ownSettingsDir)
	localHubProjectID := ""
	if localSettings != nil {
		localHubProjectID = localSettings.GetHubProjectID()
	}
	if localHubProjectID == "" && ownSettingsDir != resolvedPath {
		if inRepoSettings, _ := loadOwn(resolvedPath); inRepoSettings != nil {
			localHubProjectID = inRepoSettings.GetHubProjectID()
		}
	}
	hubLookupID := localHubProjectID
	if hubLookupID == "" {
		hubLookupID = projectID
	}
	hubProject, err := getLinkedProject(ctx, client, hubLookupID)
	if err != nil {
		util.Debugf("Error checking project link status: %v", err)
	}
	// A user access token is scoped to one existing project and cannot
	// register projects: a 404 on the lookup most likely means the token
	// lacks project:read. Say so instead of matching by name and trying to
	// register (ptone/scion#3319).
	if hubProject == nil && err == nil && authInfo.MethodType == "bearer" && hubsync.IsUserAccessToken(os.Getenv("SCION_HUB_TOKEN")) {
		return hubsync.ScopedTokenProjectNotFoundError(hubLookupID)
	}

	if hubProject != nil && hubProject.Name == projectName {
		// Already linked — still call register so the server can backfill
		// the membership group if it was created before group support.
		if _, err := registerProjectOnHub(ctx, client, endpoint, hubLookupID, projectName, resolvedPath, isGlobal); err != nil {
			util.Debugf("Failed to register during re-link (non-fatal): %v", err)
		}
		fmt.Fprintf(os.Stderr, "Project '%s' is already linked to the Hub (ID: %s)\n", projectName, hubLookupID)
	} else {
		if hubProject != nil && localHubProjectID != "" {
			// This project's own hub.projectId points to a different project on the
			// Hub — stale link. In V1 settings, hub.projectId and project_id share
			// a single field, so a previous link may have overwritten the local
			// project_id with the stale hub project ID. Regenerate from the marker
			// file or directory to get the true local identity before
			// re-registering.
			fmt.Fprintf(os.Stderr, "Warning: local project '%s' was linked to hub project '%s' (ID: %s). Re-linking.\n",
				projectName, hubProject.Name, hubLookupID)

			// Clear the stale hub project ID
			if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigHubProjectIDKey, "", isGlobal); err != nil {
				util.Debugf("Failed to clear stale %s: %v", projectkeys.ConfigHubProjectIDKey, err)
			}

			// Regenerate the local project ID from the marker file or directory
			if markerID, err := config.ReadProjectIDStrict(resolvedPath); err == nil && markerID != "" {
				projectID = markerID
			} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("failed to read project-id: %w", err)
			} else {
				projectID = config.GenerateProjectID()
				if err := syncProjectIDFile(resolvedPath, isGlobal, projectID); err != nil {
					return err
				}
			}
			if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigProjectIDKey, projectID, isGlobal); err != nil {
				return fmt.Errorf("failed to save project_id: %w", err)
			}
		} else if hubProject != nil {
			// The lookup ID (either from a project_id collision or an inherited
			// global hub.projectId) matched a different project on the Hub.
			// This is not a genuine link for THIS project — ignore the match
			// and proceed to register or link by name.
			util.Debugf("Project ID %s matched hub project '%s' but is not an explicit link for local project '%s'; ignoring",
				hubLookupID, hubProject.Name, projectName)
			hubProject = nil
		}
		// Check for existing projects with the same name
		resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{
			Name: projectName,
		})
		if err != nil {
			return fmt.Errorf("failed to search for matching projects: %w", err)
		}

		if len(resp.Projects) > 0 {
			// Found matching projects - ask user what to do
			matches := make([]hubsync.ProjectMatch, len(resp.Projects))
			for i, g := range resp.Projects {
				matches[i] = hubsync.ProjectMatch{
					ID:        g.ID,
					Name:      g.Name,
					Slug:      g.Slug,
					GitRemote: g.GitRemote,
				}
			}

			baseSlug := api.Slugify(projectName)
			nextSlug := hubsync.NextSlugFromMatches(baseSlug, matches)
			choice, selectedID, err := hubsync.ShowMatchingProjectsPrompt(projectName, matches, nextSlug, autoConfirm, nonInteractive)
			if err != nil {
				return err
			}
			switch choice {
			case hubsync.ProjectChoiceCancel:
				return fmt.Errorf("linking cancelled")
			case hubsync.ProjectChoiceLink:
				// Register with the selected project's ID so the hub creates
				// the membership group (and adds this user as owner) if it
				// doesn't already exist.
				if _, err := registerProjectOnHub(ctx, client, endpoint, selectedID, projectName, resolvedPath, isGlobal); err != nil {
					util.Debugf("Failed to register during link (non-fatal): %v", err)
				}
				hubLookupID = selectedID
				fmt.Fprintf(os.Stderr, "Linked to existing project (ID: %s)\n", selectedID)
			case hubsync.ProjectChoiceRegisterNew:
				// Register as a new project on the Hub using the local project_id.
				hubProjectID, err := registerProjectOnHub(ctx, client, endpoint, projectID, projectName, resolvedPath, isGlobal)
				if err != nil {
					return err
				}
				hubLookupID = hubProjectID
			}
		} else {
			// No matching projects - create new one
			hubProjectID, err := registerProjectOnHub(ctx, client, endpoint, projectID, projectName, resolvedPath, isGlobal)
			if err != nil {
				return err
			}
			hubLookupID = hubProjectID
		}
	}

	// Use the hub project ID for all hub API calls from here on
	effectiveHubProjectID := hubLookupID
	if effectiveHubProjectID == "" {
		effectiveHubProjectID = projectID
	}

	// If this host is a registered broker, add it as a provider for this project
	localBrokerID, localBrokerName := getLocalBrokerInfo(settings)
	if localBrokerID != "" {
		addReq := &hubclient.AddProviderRequest{
			BrokerID:  localBrokerID,
			LocalPath: resolvedPath,
		}
		if _, err := client.Projects().AddProvider(ctx, effectiveHubProjectID, addReq); err != nil {
			util.Debugf("Failed to add broker as provider during link: %v", err)
		} else {
			util.Debugf("Registered local broker %s as provider for project %s", localBrokerName, effectiveHubProjectID)
		}
	}

	// Keep .scion/project-id and settings hub.project_id in sync so commands
	// reading either location never disagree. Sync .scion/project-id before
	// updating settings so GetProjectConfigDir resolves to the matching
	// external config directory, migrating any existing external project
	// directory when the project ID changes so custom settings and agent homes
	// are not orphaned.
	var oldExtConfigDir string
	if projectUsesProjectIDFile(resolvedPath, isGlobal) {
		if extDir, err := config.GetGitProjectExternalConfigDir(resolvedPath); err == nil {
			oldExtConfigDir = extDir
		}
	}
	if err := syncProjectIDFile(resolvedPath, isGlobal, effectiveHubProjectID); err != nil {
		return err
	}
	if projectUsesProjectIDFile(resolvedPath, isGlobal) {
		projectID = effectiveHubProjectID
		if newExtConfigDir, err := config.GetGitProjectExternalConfigDir(resolvedPath); err == nil {
			migrateExternalProjectDir(oldExtConfigDir, newExtConfigDir)
		}
	}

	// Always record the hub project ID in this project's own settings, even
	// when it equals the local project_id, so the link never depends on a
	// value inherited from another settings file.
	if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigHubProjectIDKey, effectiveHubProjectID, isGlobal); err != nil {
		return fmt.Errorf("failed to save hub project ID: %w", err)
	}

	// Mark the project as linked. hub.enabled is not written: it is
	// deprecated and ignored.
	if err := config.UpdateSetting(resolvedPath, "hub.linked", "true", isGlobal); err != nil {
		return fmt.Errorf("failed to save linked state: %w", err)
	}

	// Record the link in the hub list: the project resolves to this hub
	// from now on, whatever hub is current. No hub endpoint is written to
	// the project's settings.
	linkOut := cmd.OutOrStdout()
	if isJSONOutput() {
		linkOut = cmd.ErrOrStderr()
	}
	linkSlug, linkName := "", projectName
	if p, err := client.Projects().Get(ctx, effectiveHubProjectID); err == nil && p != nil {
		linkSlug, linkName = p.Slug, p.Name
	}
	recordLinkEntry(linkOut, cmd.ErrOrStderr(), endpoint, effectiveHubProjectID, linkSlug, linkName, resolvedPath)

	if isJSONOutput() {
		return outputJSON(hubLinkJSONResult(projectName, projectID, effectiveHubProjectID, endpoint))
	}

	fmt.Println()
	fmt.Printf("Project '%s' is now linked to the Hub.\n", projectName)

	// Offer to sync project templates to Hub
	offerTemplateSyncOnLinkFn(resolvedPath, endpoint, effectiveHubProjectID, isGlobal)

	// Display available brokers for this project
	listBrokersForProject(ctx, client, endpoint, effectiveHubProjectID)

	return nil
}

// projectUsesProjectIDFile reports whether resolvedPath is a local project
// .scion directory that stores its identity in <resolvedPath>/project-id.
// Global (~/.scion), non-.scion workspace roots (broker-workspace records),
// and external config directories under ~/.scion/project-configs/ do not.
func projectUsesProjectIDFile(resolvedPath string, isGlobal bool) bool {
	if isGlobal || resolvedPath == "" {
		return false
	}
	clean := filepath.Clean(resolvedPath)
	if filepath.Base(clean) != config.DotScion {
		return false
	}
	if globalDir, err := config.GetGlobalDir(); err == nil && globalDir != "" {
		configsDir := filepath.Join(globalDir, config.ProjectConfigsDir)
		if within, err := pathcanon.Within(configsDir, clean); err == nil && within {
			return false
		}
	}
	return true
}

// syncProjectIDFile ensures <resolvedPath>/project-id is a regular file
// containing projectID when resolvedPath uses a project-id file. Existing
// symlinked, non-regular, or unreadable markers fail closed.
func syncProjectIDFile(resolvedPath string, isGlobal bool, projectID string) error {
	if !projectUsesProjectIDFile(resolvedPath, isGlobal) {
		return nil
	}
	existing, err := config.ReadProjectIDStrict(resolvedPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to read project-id: %w", err)
	}
	if existing == projectID {
		return nil
	}
	if err := config.WriteProjectIDStrict(resolvedPath, projectID); err != nil {
		return fmt.Errorf("failed to write project-id: %w", err)
	}
	return nil
}

// migrateExternalProjectDir renames an external project directory under
// ~/.scion/project-configs/<slug>__<short-uuid> when a project's ID changes
// during hub link/re-link, preserving existing settings, templates, and agent
// homes. It is a no-op unless both paths are distinct external project config
// directories directly under ~/.scion/project-configs/, the old directory is
// a real directory, and the new path does not yet exist.
func migrateExternalProjectDir(oldExtConfigDir, newExtConfigDir string) {
	if oldExtConfigDir == "" || newExtConfigDir == "" || oldExtConfigDir == newExtConfigDir {
		return
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil || globalDir == "" {
		return
	}
	configsDir := filepath.Clean(filepath.Join(globalDir, config.ProjectConfigsDir))
	oldProjectDir := filepath.Clean(filepath.Dir(oldExtConfigDir))
	newProjectDir := filepath.Clean(filepath.Dir(newExtConfigDir))
	if oldProjectDir == newProjectDir {
		return
	}
	if filepath.Dir(oldProjectDir) != configsDir || filepath.Dir(newProjectDir) != configsDir {
		return
	}
	oldInfo, err := os.Lstat(oldProjectDir)
	if err != nil || !oldInfo.IsDir() {
		return
	}
	if _, err := os.Lstat(newProjectDir); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err := os.Rename(oldProjectDir, newProjectDir); err != nil {
		util.Debugf("Failed to migrate external project directory from %s to %s: %v", oldProjectDir, newProjectDir, err)
		return
	}
	util.Debugf("Migrated external project directory from %s to %s", oldProjectDir, newProjectDir)
}

// templateSyncHubContext builds the hub context that template sync uses
// after hub link. It targets the just-linked hub projectID, whatever the
// environment or flags say. isGlobal comes from the caller's own
// ResolveProjectPath call, so the path is not resolved a second time.
func templateSyncHubContext(projectPath, endpoint, projectID string, isGlobal bool) (*HubContext, error) {
	settings, err := loadSettingsForTarget(projectPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load settings for template sync: %w", err)
	}
	client, err := getHubClient(settings)
	if err != nil {
		return nil, fmt.Errorf("failed to create Hub client for template sync: %w", err)
	}
	return &HubContext{
		Client:      client,
		Endpoint:    endpoint,
		ProjectPath: projectPath,
		ProjectID:   projectID,
		Settings:    settings,
		IsGlobal:    isGlobal,
	}, nil
}

// offerTemplateSyncOnLinkFn lets tests see the project ID that hub link
// passes to template sync.
var offerTemplateSyncOnLinkFn = offerTemplateSyncOnLink

// offerTemplateSyncOnLink detects local project templates and prompts
// the user to sync them to the Hub during project linking.
func offerTemplateSyncOnLink(projectPath, endpoint, projectID string, isGlobal bool) {
	// List project-scoped templates
	_, projectTemplates, err := config.ListTemplatesGrouped()
	if err != nil || len(projectTemplates) == 0 {
		return
	}

	if !util.IsTerminal() {
		fmt.Printf("\nSkipping template sync (non-interactive mode).\n")
		fmt.Println("Run 'scion templates sync <name>' to upload project templates.")
		return
	}

	hubCtx, err := templateSyncHubContext(projectPath, endpoint, projectID, isGlobal)
	if err != nil {
		fmt.Printf("Warning: %v\n", err)
		return
	}

	syncNewTemplatesOnLink(hubCtx, projectTemplates, func(prompt string) bool {
		return hubsync.ConfirmAction(prompt, true, autoConfirm)
	})
}

// registerProjectOnHub registers a new project on the Hub. endpoint is the
// hub's endpoint, used to choose the registration's labels (see
// hubsync.LinkedProjectLabels).
func registerProjectOnHub(ctx context.Context, client hubclient.Client, endpoint, projectID, projectName, projectPath string, isGlobal bool) (string, error) {
	var gitRemote string
	if !isGlobal {
		gitRemote = util.GetGitRemote()
	}

	req := &hubclient.RegisterProjectRequest{
		ID:        projectID,
		Name:      projectName,
		GitRemote: util.NormalizeGitRemote(gitRemote),
		Path:      projectPath,
		Labels:    hubsync.LinkedProjectLabels(endpoint, gitRemote),
	}

	resp, err := client.Projects().Register(ctx, req)
	if err != nil {
		return "", fmt.Errorf("failed to register project: %w", err)
	}

	if resp.Created {
		fmt.Fprintf(os.Stderr, "Created new project: %s (ID: %s)\n", resp.Project.Name, resp.Project.ID)
	} else {
		fmt.Fprintf(os.Stderr, "Linked to existing project: %s (ID: %s)\n", resp.Project.Name, resp.Project.ID)
	}

	return resp.Project.ID, nil
}

func runHubUnlink(cmd *cobra.Command, args []string) error {
	// Resolve project path
	gp := projectPath
	if gp == "" && globalMode {
		gp = "global"
	}

	resolvedPath, isGlobal, err := config.ResolveProjectPath(gp)
	if err != nil {
		return fmt.Errorf("failed to resolve project path: %w", err)
	}

	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	// Check if project is currently linked: hub.linked is true in the
	// project's own settings, or it is unset (a project that was never
	// linked, or registered before the link was recorded; unlinking it opts
	// it out of the auto-link). An explicit false means the project is
	// already unlinked.
	ownLinked := hubsync.ProjectLinkedSetting(resolvedPath, isGlobal)
	if !unlinkGateOpen(ownLinked) {
		// A link entry left behind (for example by an older unlink) goes
		// too, so the directory no longer resolves to that hub.
		removeLinkEntry(cmd.ErrOrStderr(), resolvedPath)
		fmt.Println("This project is not linked to the Hub.")
		return nil
	}
	// Whether a hub project for this directory is known to exist, so the
	// output does not claim agents remain on the Hub when nothing was ever
	// registered there.
	onHub := (ownLinked != nil && *ownLinked) || settings.GetHubProjectID() != "" ||
		hubHasProjectForUnlink(settings)

	// Get project name for display
	var projectName string
	if isGlobal {
		projectName = "global"
	} else {
		gitRemote := util.GetGitRemote()
		if gitRemote != "" {
			projectName = util.ExtractRepoName(gitRemote)
		} else {
			projectName = config.GetProjectName(resolvedPath)
		}
	}

	// Show confirmation prompt
	if !hubsync.ShowProjectUnlinkPrompt(projectName, autoConfirm) {
		return fmt.Errorf("unlinking cancelled")
	}

	if err := markProjectUnlinked(cmd.ErrOrStderr(), resolvedPath, isGlobal); err != nil {
		return err
	}

	message := fmt.Sprintf("Project '%s' has been unlinked from the Hub.", projectName)
	if !onHub {
		message = fmt.Sprintf("Project '%s' marked as unlinked; agent commands here will refuse until 'scion hub link'.", projectName)
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "hub unlink",
			Message: message,
			Details: map[string]interface{}{
				"project": projectName,
			},
		})
	}

	fmt.Println()
	fmt.Println(message)
	if onHub {
		fmt.Println("The project and its agents remain on the Hub for other brokers.")
		fmt.Println("Agents on this machine for this project keep running on the broker; manage them with '--project <hub-slug>' or re-link.")
		fmt.Println("Agent commands in this project refuse until you re-link with 'scion hub link'.")
	}
	if onHub {
		fmt.Printf("Use \"scion hub projects delete '%s'\" to remove project from hub entirely.\n", projectName)
	}

	return nil
}

// markProjectUnlinked records an unlink in the project's own settings, as
// 'scion hub unlink' does: hub.linked=false, the hub project ID cleared, and
// the directory's link entry removed from the hub list. hub.enabled is left
// alone: agent commands in the project refuse with a pointer to 'scion hub
// link' while hub.linked is false. Every local unlink goes through it.
func markProjectUnlinked(stderr io.Writer, resolvedPath string, isGlobal bool) error {
	if err := config.UpdateSetting(resolvedPath, "hub.linked", "false", isGlobal); err != nil {
		return fmt.Errorf("failed to save linked state: %w", err)
	}
	if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigHubProjectIDKey, "", isGlobal); err != nil {
		util.Debugf("Failed to clear %s: %v", projectkeys.ConfigHubProjectIDKey, err)
	}
	removeLinkEntry(stderr, resolvedPath)
	return nil
}

// unlinkGateOpen reports whether 'scion hub unlink' has a link to remove.
// ownLinked is hub.linked from the project's own settings (nil when unset).
// A recorded link (true) counts; so does an unset value, which covers
// projects registered before registration recorded the link and projects
// never linked (unlinking those opts them out of the auto-link). An explicit
// false means the project is already unlinked.
func unlinkGateOpen(ownLinked *bool) bool {
	return ownLinked == nil || *ownLinked
}

// hubHasProjectForUnlink is a best-effort check that the hub has a project
// with this directory's project ID, used only to word the unlink output. Any
// failure (no endpoint, unreachable hub, not found) returns false.
func hubHasProjectForUnlink(settings *config.Settings) bool {
	if settings == nil || settings.ProjectID == "" || !hubConfigured() {
		return false
	}
	client, err := getHubClient(settings)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	project, err := getLinkedProject(ctx, client, settings.ProjectID)
	return err == nil && project != nil
}

// DefaultBrokerPort is the default port for the local broker server.
const DefaultBrokerPort = 9800

// BrokerHealthResponse represents the response from the broker /healthz endpoint.
type BrokerHealthResponse struct {
	Status  string            `json:"status"`
	Version string            `json:"version"`
	Mode    string            `json:"mode"`
	Uptime  string            `json:"uptime"`
	Checks  map[string]string `json:"checks"`
}

// checkLocalBrokerServer checks if the local broker server is running and healthy.
// Returns the health response if healthy, or an error if not accessible.
func checkLocalBrokerServer(port int) (*BrokerHealthResponse, error) {
	return checkLocalBrokerServerTimeout(port, 5*time.Second)
}

// checkLocalBrokerServerTimeout is checkLocalBrokerServer with the given
// HTTP timeout.
func checkLocalBrokerServerTimeout(port int, timeout time.Duration) (*BrokerHealthResponse, error) {
	if port <= 0 {
		port = DefaultBrokerPort
	}

	url := fmt.Sprintf("http://localhost:%d/healthz", port)

	client := &http.Client{
		Timeout: timeout,
	}

	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("broker server not responding: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("broker server returned status %d", resp.StatusCode)
	}

	var health BrokerHealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		return nil, fmt.Errorf("failed to parse health response: %w", err)
	}

	return &health, nil
}

// isProjectLinked checks if the project exists on the Hub.
func isProjectLinked(ctx context.Context, client hubclient.Client, projectID string) (bool, error) {
	project, err := getLinkedProject(ctx, client, projectID)
	return project != nil, err
}

// getLinkedProject returns the hub project for the given ID, or nil if not found.
func getLinkedProject(ctx context.Context, client hubclient.Client, projectID string) (*hubclient.Project, error) {
	if projectID == "" {
		return nil, nil
	}

	project, err := client.Projects().Get(ctx, projectID)
	if err != nil {
		if apiclient.IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}

	return project, nil
}

// noBrokerHint says how to get a runtime broker for a project that has
// none. On the local workstation hub the broker is the workstation server's
// own (its absence usually means 'image_registry' is missing, which 'scion
// server start' reports); elsewhere a broker host registers itself.
func noBrokerHint(endpoint string) string {
	if isLocalWorkstationEndpoint(endpoint) {
		return "The local server runs the broker: start or restart it with 'scion server start' (or 'scion server restart')."
	}
	return "Register one with 'scion runtime-broker register'"
}

// listBrokersForProject fetches and displays available runtime brokers for a project.
func listBrokersForProject(ctx context.Context, client hubclient.Client, endpoint, projectID string) {
	resp, err := client.RuntimeBrokers().List(ctx, &hubclient.ListBrokersOptions{
		ProjectID: projectID,
	})
	if err != nil {
		util.Debugf("Failed to list brokers for project: %v", err)
		return
	}

	if len(resp.Brokers) == 0 {
		fmt.Println()
		fmt.Println("Warning: This project has no active runtime brokers.")
		fmt.Println(noBrokerHint(endpoint))
		return
	}

	fmt.Println()
	fmt.Println("Runtime brokers available for this project:")
	for _, b := range resp.Brokers {
		status := b.Status
		if status == "" {
			status = "unknown"
		}
		fmt.Printf("  - %s (%s)\n", b.Name, status)
	}
}

// hubProjectGitSourceLabels returns the git source labels `hub project
// create` sends for gitURL. The source-url keeps the URL as entered apart from
// userinfo, query and fragment (util.SanitizeGitSourceURL). Either URL label
// is omitted when the URL cannot be sanitized unambiguously.
func hubProjectGitSourceLabels(gitURL, defaultBranch string) map[string]string {
	labels := map[string]string{store.LabelDefaultBranch: defaultBranch}
	if cloneURL := hubProjectCloneURLLabel(gitURL); cloneURL != "" {
		labels[store.LabelCloneURL] = cloneURL
	}
	if src := util.SanitizeGitSourceURL(gitURL); src != "" {
		labels[store.LabelSourceURL] = src
	}
	return labels
}

// hubProjectCloneURLLabel derives the clone-url label for `hub project create`
// from the user's git URL via util.HTTPSCloneURL, which sanitizes it first
// (userinfo, query and fragment dropped: the hub refuses a clone-url with any
// of them) and maps scp and ssh:// remotes to HTTPS. It returns "" when the
// URL cannot be sanitized unambiguously.
func hubProjectCloneURLLabel(gitURL string) string {
	return util.HTTPSCloneURL(gitURL)
}

// projectHasAgentsMessage formats the hub's 409 refusal of a project delete
// whose agents remain (details.agents), listing the agents (including any
// per-agent placementRefusal flag), the placement docs link when present, and
// the --force hint, and returns the refusal's details. ok is false for any
// other error.
func projectHasAgentsMessage(err error) (string, map[string]interface{}, bool) {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		return "", nil, false
	}
	agents, ok := apiErr.Details["agents"].([]interface{})
	if !ok || len(agents) == 0 {
		return "", nil, false
	}
	var b strings.Builder
	b.WriteString("failed to delete project: it still has agents that are not deleted:")
	var hasPlacementRefusal bool
	for _, raw := range agents {
		a, _ := raw.(map[string]interface{})
		slug, _ := a["slug"].(string)
		id, _ := a["id"].(string)
		fmt.Fprintf(&b, "\n  - %s (%s)", slug, id)
		if st, _ := a["deletionState"].(string); st != "" {
			fmt.Fprintf(&b, ", delete %s", st)
		}
		if pr, _ := a["placementRefusal"].(string); pr != "" {
			fmt.Fprintf(&b, ", inconsistent placement (%s)", pr)
			hasPlacementRefusal = true
		}
	}
	if truncated, _ := apiErr.Details["truncated"].(bool); truncated {
		b.WriteString("\n  - ... and more")
	}
	docsURL, _ := apiErr.Details["placementDocsUrl"].(string)
	if hasPlacementRefusal {
		b.WriteString("\nAgents with inconsistent saved placement cannot be deleted individually")
		if docsURL != "" {
			fmt.Fprintf(&b, "; see %s", docsURL)
		}
	} else if docsURL != "" {
		fmt.Fprintf(&b, "\nSee %s", docsURL)
	}
	b.WriteString("\nDelete these agents first, or use --force to delete the project anyway (agent runtime deletes are then best-effort).")
	return b.String(), apiErr.Details, true
}
