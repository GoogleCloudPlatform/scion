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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	secretProjectScope string
	secretBrokerScope  string
	secretAgentScope   string
	secretScope        string
	secretType         string
	secretTarget       string
	secretAllowProgeny bool
)

// hubSecretCmd is the parent command for secret operations
var hubSecretCmd = &cobra.Command{
	Use:   "secret",
	Short: "Manage secrets",
	Long: `Manage secrets stored in the Hub.

Secrets are write-only values that can never be retrieved after creation.
They are injected into agents at runtime but never exposed via the API.

Secrets can be scoped to:
  - Broker: Available to agents running on a specific Runtime Broker
  - Hub: Available to all agents across the entire hub (admin-only writes)
  - Project: Available to agents in a specific project
  - User (default): Available to all your agents
  - Agent: Bound to a single agent (--agent <name|id>; requires hub.agent_secrets)

Secrets are resolved hierarchically when an agent starts (highest wins):
  runtime_broker < hub < project < user < agent
Non-empty create-request environment values still take precedence over all scopes.

Examples:
  # Set a user-scoped secret
  scion hub secret set ANTHROPIC_API_KEY sk-...

  # Set a hub-scoped secret
  scion hub secret set --scope hub ANTHROPIC_API_KEY sk-...

  # Set a project-scoped secret (infer project from current directory)
  scion hub secret set --project DATABASE_PASSWORD mypassword

  # List all user secrets (metadata only, no values)
  scion hub secret get

  # Get secret metadata
  scion hub secret get ANTHROPIC_API_KEY

  # Delete a secret
  scion hub secret clear ANTHROPIC_API_KEY`,
}

// hubSecretSetCmd sets a secret
var hubSecretSetCmd = &cobra.Command{
	Use:   "set KEY VALUE",
	Short: "Set a secret",
	Long: `Set a secret in the Hub.

The value is stored securely and can never be retrieved after creation.
Only metadata (key, scope, creation time) can be viewed.

By default, secrets are scoped to the current user. Use --project or --broker
to set secrets at different scopes.

Secret types control how the value is made available to agents:
  - environment (default): Injected as an environment variable
  - file: Written to the filesystem at the specified target path
  - on_demand: Never placed in the container; fetched explicitly by agents with
    'scion secret get --value KEY' (project and agent scope only)

For file secrets, prefix the value with @ to read from a file:
  scion hub secret set --type file --target /etc/ssl/cert.pem TLS_CERT @cert.pem

To read the value from stdin without exposing it in shell history or process
listings, pass '-' as VALUE (trailing CR/LF is trimmed for non-file types; type is unchanged):
  printf %s "$V" | scion hub secret set --agent my-agent API_KEY -

Examples:
  scion hub secret set API_KEY sk-abc123
  printf %s "$V" | scion hub secret set API_KEY -
  scion hub secret set --scope hub API_KEY sk-abc123
  scion hub secret set --project DATABASE_PASSWORD mypassword
  scion hub secret set --project --type on_demand API_TOKEN sk-abc123
  scion hub secret set --type file --target /home/scion/.ssh/id_rsa SSH_KEY @~/.ssh/id_rsa`,
	Args: cobra.ExactArgs(2),
	RunE: runSecretSet,
}

// hubSecretGetCmd gets secret metadata
var hubSecretGetCmd = &cobra.Command{
	Use:   "get [KEY]",
	Short: "Get secret metadata",
	Long: `Get secret metadata from the Hub.

Secret values are never returned. This command only shows metadata
such as the key name, scope, version, and timestamps.

Without a key, lists all secrets for the scope.
With a key, returns metadata for the specific secret.

Examples:
  scion hub secret get                    # List all user secrets
  scion hub secret get API_KEY            # Get specific secret metadata
  scion hub secret get --project          # List project secrets
  scion hub secret get --project API_KEY  # Get project secret metadata`,
	Args: cobra.MaximumNArgs(1),
	RunE: runSecretGet,
}

// hubSecretListCmd lists secrets
var hubSecretListCmd = &cobra.Command{
	Use:   "list",
	Short: "List secrets",
	Long: `List all secrets for a scope from the Hub.

Secret values are never returned. This command only shows metadata
such as the key name, scope, type, version, and timestamps.

By default, lists user-scoped secrets. Use --project or --broker
to list secrets at different scopes.

Examples:
  scion hub secret list                    # List all user secrets
  scion hub secret list --project          # List project secrets
  scion hub secret list --json             # Output as JSON (metadata only)
  scion hub secret list --format json      # Same, via the global flag`,
	Args: cobra.NoArgs,
	RunE: runSecretList,
}

// hubSecretUpdateCmd updates secret metadata without changing the value
var hubSecretUpdateCmd = &cobra.Command{
	Use:   "update KEY",
	Short: "Update secret metadata",
	Long: `Update secret metadata without re-entering the secret value.

Only the specified flags are updated; all other fields remain unchanged.
At least one metadata flag must be provided.

Examples:
  scion hub secret update API_KEY --description "Production API key"
  scion hub secret update API_KEY --injection-mode always
  scion hub secret update --project API_KEY --type on_demand
  scion hub secret update API_KEY --allow-progeny
  scion hub secret update --project API_KEY --description "Project key"`,
	Args: secretUpdateArgs,
	RunE: runSecretUpdate,
}

// hubSecretClearCmd clears a secret
var hubSecretClearCmd = &cobra.Command{
	Use:     "clear KEY",
	Aliases: []string{"delete"},
	Short:   "Clear a secret",
	Long: `Remove a secret from the Hub.

Examples:
  scion hub secret clear API_KEY
  scion hub secret clear --project API_KEY
  scion hub secret clear --broker API_KEY
  scion hub secret delete --agent my-agent API_KEY`,
	Args: cobra.ExactArgs(1),
	RunE: runSecretClear,
}

func init() {
	hubCmd.AddCommand(hubSecretCmd)
	hubSecretCmd.AddCommand(hubSecretSetCmd)
	hubSecretCmd.AddCommand(hubSecretGetCmd)
	hubSecretCmd.AddCommand(hubSecretListCmd)
	hubSecretCmd.AddCommand(hubSecretClearCmd)
	hubSecretCmd.AddCommand(hubSecretUpdateCmd)

	// Add scope flags to all subcommands.
	// --scope selects the scope level (hub, user). --project/--broker select their
	// respective scopes and support both bare usage (infer from settings) and
	// explicit name/ID via --project=<name|id>. --agent selects agent scope and
	// requires an agent name or ID.
	for _, cmd := range []*cobra.Command{hubSecretSetCmd, hubSecretGetCmd, hubSecretListCmd, hubSecretClearCmd, hubSecretUpdateCmd} {
		cmd.Flags().StringVar(&secretScope, "scope", "", "Scope level: hub, user (default: user)")
		cmd.Flags().StringVar(&secretProjectScope, "project", "", "Project scope (bare flag infers current project, or use --project=<name|id>)")
		cmd.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel

		cmd.Flags().StringVar(&secretBrokerScope, "broker", "", "Broker scope (bare flag infers current broker, or use --broker=<name|id>)")
		cmd.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel

		cmd.Flags().StringVar(&secretAgentScope, "agent", "", "Agent scope (--agent <name|id>)")
	}

	// Type and target flags for set command
	hubSecretSetCmd.Flags().StringVar(&secretType, "type", "", "Secret type: environment (default), file, on_demand")
	hubSecretSetCmd.Flags().StringVar(&secretTarget, "target", "", "Projection target (env var name or file path; defaults to KEY; not supported for on_demand)")
	hubSecretSetCmd.Flags().BoolVar(&secretAllowProgeny, "allow-progeny", false, "Allow creator's progeny agents to access this secret (user scope only)")

	// Metadata flags for update command
	hubSecretUpdateCmd.Flags().StringP("description", "d", "", "Description for the secret")
	hubSecretUpdateCmd.Flags().String("injection-mode", "", "Injection mode: always or as_needed")
	hubSecretUpdateCmd.Flags().String("type", "", "Secret type: environment, file, on_demand")
	hubSecretUpdateCmd.Flags().String("target", "", "Projection target (env var name or file path; not supported for on_demand)")
	hubSecretUpdateCmd.Flags().Bool("allow-progeny", false, "Allow creator's progeny agents to access this secret (user scope only)")
	hubSecretUpdateCmd.Flags().Bool("allow-auth-refresh", false, "Allow eligible agents to refresh this file secret via key-scoped CAS write-back")
}

// resolveSecretScope determines the scope and scopeID based on flags.
// When --project is used bare (no value), the project is inferred (see
// inferScopeProject); a bare --broker infers the broker from settings.
// When a value is provided, it is returned as-is and may need further resolution
// (name/slug to UUID) via resolveScopeID.
func resolveSecretScope(cmd *cobra.Command, settings *config.Settings) (hubScopeTarget, error) {
	scopeSet := cmd.Flags().Changed("scope")
	projectSet := cmd.Flags().Changed("project")
	brokerSet := cmd.Flags().Changed("broker")
	agentSet := cmd.Flags().Changed("agent")

	// Enforce mutual exclusivity
	setCount := 0
	if scopeSet {
		setCount++
	}
	if projectSet {
		setCount++
	}
	if brokerSet {
		setCount++
	}
	if agentSet {
		setCount++
	}
	if setCount > 1 {
		return hubScopeTarget{}, newUsageError("cannot specify more than one of --scope, --project, --broker, and --agent")
	}

	if agentSet {
		if strings.TrimSpace(secretAgentScope) == "" {
			return hubScopeTarget{}, newUsageError("--agent requires an agent name or ID")
		}
		return hubScopeTarget{scope: "agent", id: secretAgentScope}, nil
	}

	if scopeSet {
		switch secretScope {
		case "hub":
			return hubScopeTarget{scope: "hub"}, nil
		case "user", "":
			return hubScopeTarget{scope: "user"}, nil
		default:
			return hubScopeTarget{}, newUsageError("invalid --scope value %q: must be 'hub' or 'user'", secretScope)
		}
	}

	if projectSet {
		projectVal := secretProjectScope
		if projectVal == scopeInferSentinel {
			projectVal = ""
		}
		if projectVal != "" {
			// Explicit value — may be a name, slug, or UUID (resolved later)
			return hubScopeTarget{scope: "project", id: projectVal, source: scopeSourceFlag}, nil
		}
		id, source, err := inferScopeProject(settings)
		if err != nil {
			return hubScopeTarget{}, err
		}
		return hubScopeTarget{scope: "project", id: id, source: source}, nil
	}

	if brokerSet {
		scope, scopeID := "runtime_broker", ""
		brokerVal := secretBrokerScope
		if brokerVal == scopeInferSentinel {
			brokerVal = ""
		}
		if brokerVal != "" {
			// Explicit value — may be a name or UUID (resolved later)
			scopeID = brokerVal
		} else {
			// Infer from settings
			if settings.Hub != nil && settings.Hub.BrokerID != "" {
				scopeID = settings.Hub.BrokerID
			} else {
				return hubScopeTarget{}, fmt.Errorf("cannot infer broker ID: not linked with Hub. Use 'scion hub link' first or provide explicit broker ID")
			}
		}
		return hubScopeTarget{scope: scope, id: scopeID}, nil
	}

	// Default to user scope
	return hubScopeTarget{scope: "user"}, nil
}

// validateSecretTypeFlag validates a --type value for secret commands.
// Empty string means unset (the server defaults to "environment").
func validateSecretTypeFlag(t string) error {
	switch t {
	case "", "environment", "file", "on_demand":
		return nil
	case "variable":
		return newUsageError(`type "variable" was removed; use "on_demand" instead`)
	default:
		return newUsageError("type must be one of: environment, file, on_demand")
	}
}

// validateHubSecretOnDemandScopeFlags enforces client-side that --type on_demand
// is only used with project or agent scope on `scion hub secret` commands.
func validateHubSecretOnDemandScopeFlags(cmd *cobra.Command) error {
	if cmd.Flags().Changed("project") || cmd.Flags().Changed("agent") {
		return nil
	}
	if cmd.Flags().Changed("scope") {
		return newUsageError("on_demand secrets are only supported at project and agent scope (cannot use --scope %s)", secretScope)
	}
	if cmd.Flags().Changed("broker") {
		return newUsageError("on_demand secrets are only supported at project and agent scope (cannot use --broker)")
	}
	return newUsageError("on_demand secrets are only supported at project and agent scope (use --project or --agent)")
}

func runSecretSet(cmd *cobra.Command, args []string) error {
	key := args[0]
	value := args[1]

	// Validate key
	if key == "" {
		return newUsageError("key cannot be empty")
	}
	if strings.ContainsAny(key, "= \t\n") {
		return newUsageError("key cannot contain spaces, tabs, newlines, or '='")
	}

	// Validate --type and on_demand constraints client-side before reading
	// stdin/@file or contacting the Hub.
	if err := validateSecretTypeFlag(secretType); err != nil {
		return err
	}
	if secretType == "on_demand" {
		if cmd.Flags().Changed("target") || secretTarget != "" {
			return newUsageError("--target cannot be used with --type on_demand")
		}
		if err := validateHubSecretOnDemandScopeFlags(cmd); err != nil {
			return err
		}
	}

	// Handle '-' to read secret value from stdin without changing the secret type,
	// or '@filename' to read file content and base64-encode. Using else-if ensures
	// a stdin secret value that happens to begin with '@' is never misinterpreted
	// as a file path.
	isFileValue := false
	if value == "-" {
		const maxStdinSecretBytes = 64 * 1024
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxStdinSecretBytes+1))
		if err != nil {
			return fmt.Errorf("failed to read secret value from stdin: %w", err)
		}
		if len(b) > maxStdinSecretBytes {
			return newUsageError("secret value from stdin exceeds 64KB limit")
		}
		value = string(b)
		if secretType != "file" {
			value = strings.TrimRight(value, "\r\n")
		}
		if value == "" {
			return newUsageError("secret value from stdin is empty")
		}
	} else if strings.HasPrefix(value, "@") {
		isFileValue = true
		filePath := value[1:]
		// Expand ~ in source file path for reading
		if strings.HasPrefix(filePath, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("failed to expand home directory: %w", err)
			}
			filePath = home + filePath[1:]
		}
		data, err := os.ReadFile(filePath)
		if err != nil {
			return fmt.Errorf("failed to read file %s: %w", filePath, err)
		}
		value = base64.StdEncoding.EncodeToString(data)
		// Default to file type when using @file syntax
		if secretType == "" {
			secretType = "file"
		}
		// Auto-set target from source file path for file secrets if not explicitly provided
		if secretType == "file" && secretTarget == "" {
			absPath, err := filepath.Abs(filePath)
			if err != nil {
				return fmt.Errorf("failed to resolve absolute path for %s: %w", filePath, err)
			}
			// Convert paths under the user's home directory to ~/ so they
			// map to the container user's home directory at projection time.
			home, err := os.UserHomeDir()
			if err == nil && strings.HasPrefix(absPath, home+"/") {
				secretTarget = "~/" + absPath[len(home)+1:]
			} else {
				secretTarget = absPath
			}
		}
	}

	client, scope, scopeID, ctx, cancel, err := resolveHubScopeForWrite(cmd, resolveSecretScope)
	if err != nil {
		return err
	}
	defer cancel()

	req := &hubclient.SetSecretRequest{
		Value:   value,
		Scope:   scope,
		ScopeID: scopeID,
		Type:    secretType,
		Target:  secretTarget,
	}
	if cmd.Flags().Changed("allow-progeny") {
		req.AllowProgeny = &secretAllowProgeny
	}

	// Plaintext values (not from @file syntax) must be sent with encoding "raw"
	// so the server stores them as-is instead of attempting base64-decode.
	// File values are already base64-encoded above and use the server's default.
	if !isFileValue {
		req.Encoding = "raw"
	}

	resp, err := client.Secrets().Set(ctx, key, req)
	if err != nil {
		return fmt.Errorf("failed to set secret: %w", err)
	}

	typeLabel := resp.Secret.SecretType
	if typeLabel == "" {
		typeLabel = "environment"
	}

	if resp.Created {
		fmt.Printf("Created secret %s (scope: %s, type: %s)\n", key, scope, typeLabel)
	} else {
		fmt.Printf("Updated secret %s (scope: %s, type: %s, version: %d)\n", key, scope, typeLabel, resp.Secret.Version)
	}

	return nil
}

func runSecretGet(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return runSecretList(cmd, nil)
	}

	client, scope, scopeID, ctx, cancel, err := resolveHubScope(cmd, resolveSecretScope)
	if err != nil {
		return err
	}
	defer cancel()

	key := args[0]
	opts := &hubclient.SecretScopeOptions{
		Scope:   scope,
		ScopeID: scopeID,
	}

	secret, err := client.Secrets().Get(ctx, key, opts)
	if err != nil {
		return fmt.Errorf("failed to get secret: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(secret)
	}

	fmt.Printf("Secret: %s\n", secret.Key)
	fmt.Printf("  Scope:   %s\n", secret.Scope)
	typeLabel := secret.SecretType
	if typeLabel == "" {
		typeLabel = "environment"
	}
	fmt.Printf("  Type:    %s\n", typeLabel)
	if secret.Target != "" && secret.Target != secret.Key {
		fmt.Printf("  Target:  %s\n", secret.Target)
	}
	if secret.SecretRef != "" {
		fmt.Printf("  Ref:     %s\n", secret.SecretRef)
	}
	fmt.Printf("  Version: %d\n", secret.Version)
	fmt.Printf("  Created: %s\n", clitime.Format(secret.Created, clitime.Full))
	fmt.Printf("  Updated: %s\n", clitime.Format(secret.Updated, clitime.Full))
	if secret.Description != "" {
		fmt.Printf("  Description: %s\n", secret.Description)
	}
	return nil
}

// secretListItem is the JSON shape of one row of "scion hub secret list".
// It carries the same metadata the table shows and never a secret value.
// State is "approved" or "pending" at user scope and empty at other
// scopes; a pending row carries its PendingID and no Version.
type secretListItem struct {
	Key          string    `json:"key"`
	State        string    `json:"state,omitempty"`
	Type         string    `json:"type"`
	AllowProgeny bool      `json:"allowProgeny"`
	Version      int       `json:"version"`
	Updated      time.Time `json:"updated"`
	PendingID    string    `json:"pendingId,omitempty"`
}

// secretListOutput is the JSON shape of "scion hub secret list".
type secretListOutput struct {
	Scope   string           `json:"scope"`
	Secrets []secretListItem `json:"secrets"`
}

func newSecretListOutput(scope string, secrets []hubclient.Secret) secretListOutput {
	out := secretListOutput{Scope: scope, Secrets: make([]secretListItem, 0, len(secrets))}
	for _, s := range secrets {
		out.Secrets = append(out.Secrets, secretListItem{
			Key:          s.Key,
			Type:         secretTypeLabel(s.SecretType),
			AllowProgeny: s.AllowProgeny,
			Version:      s.Version,
			Updated:      s.Updated,
		})
	}
	return out
}

// secretTypeLabel returns the displayed secret type, defaulting to
// "environment" when the Hub leaves it empty.
func secretTypeLabel(t string) string {
	if t == "" {
		return "environment"
	}
	return t
}

// newSecretListOutputWithPending is the user-scope list output: approved
// and pending secrets with a state each, in the Hub's order (by key,
// approved before pending).
func newSecretListOutputWithPending(items []hubclient.SecretListItem) secretListOutput {
	out := secretListOutput{Scope: "user", Secrets: make([]secretListItem, 0, len(items))}
	for _, it := range items {
		switch {
		case it.Secret != nil:
			out.Secrets = append(out.Secrets, secretListItem{
				Key:          it.Secret.Key,
				State:        it.State,
				Type:         secretTypeLabel(it.Secret.SecretType),
				AllowProgeny: it.Secret.AllowProgeny,
				Version:      it.Secret.Version,
				Updated:      it.Secret.Updated,
			})
		case it.Pending != nil:
			out.Secrets = append(out.Secrets, secretListItem{
				Key:          it.Pending.Key,
				State:        it.State,
				Type:         secretTypeLabel(it.Pending.Type),
				AllowProgeny: it.Pending.AllowProgeny,
				Updated:      it.Pending.Updated,
				PendingID:    it.Pending.ID,
			})
		}
	}
	return out
}

// runUserSecretList lists the caller's user secrets with a STATE column:
// approved secrets and the pending secrets agents saved that wait for
// approval. It returns handled=false when the Hub refuses the merged list
// (a credential the pending endpoints do not serve), so the caller falls
// back to the approved list.
func runUserSecretList(ctx context.Context, client hubclient.Client) (handled bool, err error) {
	resp, err := client.Secrets().ListWithPending(ctx)
	if err != nil {
		if apiclient.IsForbiddenError(err) {
			return false, nil
		}
		return true, fmt.Errorf("failed to list secrets: %w", err)
	}
	if resp.Items == nil {
		// A Hub without the merged list answers with the approved list only.
		resp.Items = make([]hubclient.SecretListItem, 0, len(resp.Secrets))
		for i := range resp.Secrets {
			resp.Items = append(resp.Items, hubclient.SecretListItem{State: "approved", Key: resp.Secrets[i].Key, Secret: &resp.Secrets[i]})
		}
	}
	out := newSecretListOutputWithPending(resp.Items)
	if isJSONOutput() {
		return true, outputJSON(out)
	}
	if len(out.Secrets) == 0 {
		fmt.Println("No secrets found (scope: user)")
		return true, nil
	}
	fmt.Println("Secrets (scope: user):")
	fmt.Printf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", "KEY", "STATE", "TYPE", "PROGENY", "VERSION", "UPDATED")
	fmt.Printf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", "------------------------------", "--------", "------------", "--------", "--------", "-----------------------")
	pending := 0
	for _, s := range out.Secrets {
		progenyLabel := "-"
		if s.AllowProgeny {
			progenyLabel = "\u2713"
		}
		version := fmt.Sprintf("v%d", s.Version)
		if s.State == "pending" {
			version = "-"
			pending++
		}
		fmt.Printf("%-30s  %-8s  %-12s  %-8s  %-8s  %s\n", truncate(terminalText(s.Key), 30), s.State, terminalText(s.Type), progenyLabel, version, clitime.Format(s.Updated, clitime.Full))
	}
	if pending > 0 {
		fmt.Println("\nPending secrets are not delivered until you approve them: scion hub secret pending list")
	}
	return true, nil
}

func runSecretList(cmd *cobra.Command, _ []string) error {
	client, scope, scopeID, ctx, cancel, err := resolveHubScope(cmd, resolveSecretScope)
	if err != nil {
		return err
	}
	defer cancel()

	if scope == "user" {
		if handled, err := runUserSecretList(ctx, client); handled {
			return err
		}
	}

	opts := &hubclient.ListSecretOptions{
		Scope:   scope,
		ScopeID: scopeID,
	}

	resp, err := client.Secrets().List(ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to list secrets: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(newSecretListOutput(scope, resp.Secrets))
	}

	if len(resp.Secrets) == 0 {
		fmt.Printf("No secrets found (scope: %s)\n", scope)
		return nil
	}

	fmt.Printf("Secrets (scope: %s):\n", scope)
	fmt.Printf("%-30s  %-12s  %-8s  %-8s  %s\n", "KEY", "TYPE", "PROGENY", "VERSION", "UPDATED")
	fmt.Printf("%-30s  %-12s  %-8s  %-8s  %s\n", "------------------------------", "------------", "--------", "--------", "-----------------------")
	for _, s := range resp.Secrets {
		typeLabel := secretTypeLabel(s.SecretType)
		progenyLabel := "-"
		if s.AllowProgeny {
			progenyLabel = "\u2713"
		}
		fmt.Printf("%-30s  %-12s  %-8s  v%-7d  %s\n", truncate(s.Key, 30), typeLabel, progenyLabel, s.Version, clitime.Format(s.Updated, clitime.Full))
	}

	return nil
}

// secretUpdateArgs is hub secret update's Args validator: exactly one
// non-empty KEY, at least one metadata flag, and valid --injection-mode /
// --type values. It runs before root's PersistentPreRunE, so these errors
// keep the usage block (ptone/scion#2859).
func secretUpdateArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(1)(cmd, args); err != nil {
		return err
	}
	if args[0] == "" {
		return fmt.Errorf("key cannot be empty")
	}

	// Check that at least one metadata flag is provided
	if !cmd.Flags().Changed("description") && !cmd.Flags().Changed("injection-mode") &&
		!cmd.Flags().Changed("type") && !cmd.Flags().Changed("target") &&
		!cmd.Flags().Changed("allow-progeny") && !cmd.Flags().Changed("allow-auth-refresh") {
		return fmt.Errorf("at least one metadata flag must be provided (--description, --injection-mode, --type, --target, --allow-progeny, --allow-auth-refresh)")
	}

	// Validate injection-mode if provided
	injectionMode, _ := cmd.Flags().GetString("injection-mode")
	if cmd.Flags().Changed("injection-mode") && injectionMode != "always" && injectionMode != "as_needed" {
		return fmt.Errorf("injection-mode must be \"always\" or \"as_needed\"")
	}

	// Validate type if provided
	if cmd.Flags().Changed("type") {
		secretTypeVal, _ := cmd.Flags().GetString("type")
		if err := validateSecretTypeFlag(secretTypeVal); err != nil {
			return err
		}
		if secretTypeVal == "on_demand" {
			if cmd.Flags().Changed("injection-mode") {
				return newUsageError("--injection-mode cannot be used with --type on_demand")
			}
			if cmd.Flags().Changed("target") {
				return newUsageError("--target cannot be used with --type on_demand")
			}
			if err := validateHubSecretOnDemandScopeFlags(cmd); err != nil {
				return err
			}
		}
	}
	return nil
}

func runSecretUpdate(cmd *cobra.Command, args []string) error {
	key := args[0]

	// Arguments and flags were validated by secretUpdateArgs.
	descChanged := cmd.Flags().Changed("description")
	injectionChanged := cmd.Flags().Changed("injection-mode")
	typeChanged := cmd.Flags().Changed("type")
	targetChanged := cmd.Flags().Changed("target")
	progenyChanged := cmd.Flags().Changed("allow-progeny")
	authRefreshChanged := cmd.Flags().Changed("allow-auth-refresh")
	injectionMode, _ := cmd.Flags().GetString("injection-mode")
	secretTypeVal, _ := cmd.Flags().GetString("type")

	client, scope, scopeID, ctx, cancel, err := resolveHubScopeForWrite(cmd, resolveSecretScope)
	if err != nil {
		return err
	}
	defer cancel()

	req := &hubclient.UpdateSecretMetaRequest{
		Scope:   scope,
		ScopeID: scopeID,
	}

	if descChanged {
		desc, _ := cmd.Flags().GetString("description")
		req.Description = &desc
	}
	if injectionChanged {
		req.InjectionMode = injectionMode
	}
	if typeChanged {
		req.Type = secretTypeVal
	}
	if targetChanged {
		target, _ := cmd.Flags().GetString("target")
		req.Target = target
	}
	if progenyChanged {
		progeny, _ := cmd.Flags().GetBool("allow-progeny")
		req.AllowProgeny = &progeny
	}
	if authRefreshChanged {
		allowAuthRefresh, _ := cmd.Flags().GetBool("allow-auth-refresh")
		req.AllowAuthRefresh = &allowAuthRefresh
	}

	secret, err := client.Secrets().UpdateMeta(ctx, key, req)
	if err != nil {
		return fmt.Errorf("failed to update secret metadata: %w", err)
	}

	typeLabel := secret.SecretType
	if typeLabel == "" {
		typeLabel = "environment"
	}

	fmt.Printf("Updated secret metadata for %s (scope: %s, type: %s, version: %d)\n", key, scope, typeLabel, secret.Version)
	return nil
}

func runSecretClear(cmd *cobra.Command, args []string) error {
	key := args[0]

	client, scope, scopeID, ctx, cancel, err := resolveHubScopeForWrite(cmd, resolveSecretScope)
	if err != nil {
		return err
	}
	defer cancel()

	opts := &hubclient.SecretScopeOptions{
		Scope:   scope,
		ScopeID: scopeID,
	}

	if err := client.Secrets().Delete(ctx, key, opts); err != nil {
		return fmt.Errorf("failed to delete secret: %w", err)
	}

	fmt.Printf("Deleted secret %s (scope: %s)\n", key, scope)
	return nil
}
