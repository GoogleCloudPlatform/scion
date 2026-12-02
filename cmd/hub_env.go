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
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// scopeInferSentinel is used as NoOptDefVal for optional-value flags such as
// --project and --broker on hub env/secret and --descendants/--ancestors/--lineage
// on list, allowing bare flag usage (e.g. --project) to infer the target.
//
// It must be printable (pflag uses NUL "\x00" as its internal usage column
// marker, so control bytes corrupt --help output) and angle-bracketed so it
// cannot collide with valid slugs, names, or UUIDs.
const scopeInferSentinel = "<inferred>"

var (
	envProjectScope string
	envBrokerScope  string
	envScope        string
	envOutputJSON   bool
	envAlways       bool
	envAsNeeded     bool
	envSecret       bool
)

// hubEnvCmd is the parent command for environment variable operations
var hubEnvCmd = &cobra.Command{
	Use:   "env",
	Short: "Manage environment variables",
	Long: `Manage environment variables stored in the Hub.

Environment variables can be scoped to:
  - Broker: Available to agents running on a specific broker
  - Hub: Available to all agents across the entire hub (admin-only writes)
  - Project: Available to agents in a specific project
  - User (default): Available to all your agents

Variables are resolved hierarchically when an agent starts, lowest precedence
first — a later scope overrides the same key set by an earlier one:
  broker -> hub -> project -> user -> agent config

A value set in your agent's config wins over all four scopes, unless it is set
to the empty string, which is a passthrough marker that lets a stored value
through.

Changed in this release: broker-scoped variables used to override every other
scope. They are now the weakest, overridden by hub, project and user.

Examples:
  # Set a user-scoped variable (two formats)
  scion hub env set API_URL=https://api.example.com
  scion hub env set API_URL https://api.example.com

  # Set a project-scoped variable (infer project from current directory)
  scion hub env set --project API_URL=https://api.example.com

  # Set a project-scoped variable for a specific project (by name, slug, or ID)
  scion hub env set --project=my-project API_URL=https://api.example.com

  # List all user variables
  scion hub env get

  # Get a specific variable
  scion hub env get API_URL

  # Delete a variable
  scion hub env clear API_URL`,
}

// hubEnvSetCmd sets an environment variable
var hubEnvSetCmd = &cobra.Command{
	Use:   "set KEY=VALUE | KEY VALUE",
	Short: "Set an environment variable",
	Long: `Set an environment variable in the Hub.

By default, variables are scoped to the current user. Use --project or --broker
to set variables at different scopes.

The value can be provided as a single argument in KEY=VALUE format, or as
two separate arguments.

Examples:
  scion hub env set API_URL=https://api.example.com
  scion hub env set API_URL https://api.example.com
  scion hub env set --project LOG_LEVEL=debug
  scion hub env set --host DATABASE_HOST localhost`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runEnvSet,
}

// hubEnvGetCmd gets environment variables
var hubEnvGetCmd = &cobra.Command{
	Use:   "get [KEY]",
	Short: "Get environment variables",
	Long: `Get environment variables from the Hub.

Without a key, lists all variables for the scope.
With a key, returns the specific variable.

Examples:
  scion hub env get                    # List all user variables
  scion hub env get API_URL            # Get specific variable
  scion hub env get --project          # List project variables
  scion hub env get --project API_URL  # Get project variable`,
	Args: cobra.MaximumNArgs(1),
	RunE: runEnvGet,
}

// hubEnvListCmd lists environment variables
var hubEnvListCmd = &cobra.Command{
	Use:   "list",
	Short: "List environment variables",
	Long: `List all environment variables for a scope from the Hub.

By default, lists user-scoped variables. Use --project or --broker
to list variables at different scopes.

Examples:
  scion hub env list                      # List all user variables
  scion hub env list --project            # List current project variables
  scion hub env list --project=my-project # List variables for a specific project
  scion hub env list --json               # Output as JSON`,
	Args: cobra.NoArgs,
	RunE: runEnvList,
}

// hubEnvClearCmd clears an environment variable
var hubEnvClearCmd = &cobra.Command{
	Use:   "clear KEY",
	Short: "Clear an environment variable",
	Long: `Remove an environment variable from the Hub.

Examples:
  scion hub env clear API_URL
  scion hub env clear --project API_URL
  scion hub env clear --broker API_URL`,
	Args: cobra.ExactArgs(1),
	RunE: runEnvClear,
}

func init() {
	hubCmd.AddCommand(hubEnvCmd)
	hubEnvCmd.AddCommand(hubEnvSetCmd)
	hubEnvCmd.AddCommand(hubEnvGetCmd)
	hubEnvCmd.AddCommand(hubEnvListCmd)
	hubEnvCmd.AddCommand(hubEnvClearCmd)

	// Add scope flags to all subcommands.
	// --scope selects the scope level (hub, user). --project/--broker select their
	// respective scopes and support both bare usage (infer from settings) and
	// explicit name/ID via --project=<name|id>.
	for _, cmd := range []*cobra.Command{hubEnvSetCmd, hubEnvGetCmd, hubEnvListCmd, hubEnvClearCmd} {
		cmd.Flags().StringVar(&envScope, "scope", "", "Scope level: hub, user (default: user)")
		cmd.Flags().StringVar(&envProjectScope, "project", "", "Project scope (bare flag infers current project, or use --project=<name|id>)")
		cmd.Flags().Lookup("project").NoOptDefVal = scopeInferSentinel

		cmd.Flags().StringVar(&envBrokerScope, "broker", "", "Broker scope (bare flag infers current broker, or use --broker=<name|id>)")
		cmd.Flags().Lookup("broker").NoOptDefVal = scopeInferSentinel
	}

	hubEnvGetCmd.Flags().BoolVar(&envOutputJSON, "json", false, "Output in JSON format")
	hubEnvListCmd.Flags().BoolVar(&envOutputJSON, "json", false, "Output in JSON format")

	// Injection mode and secret flags for set command
	hubEnvSetCmd.Flags().BoolVar(&envAlways, "always", false, "Always inject this variable at its scope")
	hubEnvSetCmd.Flags().BoolVar(&envAsNeeded, "as-needed", false, "Only inject when requested by a template (default)")
	hubEnvSetCmd.Flags().BoolVar(&envSecret, "secret", false, "Treat as a secret (encrypted, value never returned)")
}

// resolveEnvScope determines the scope and scopeID based on flags.
// When --project is used bare (no value), the project is inferred (see
// inferScopeProject); a bare --broker infers the broker from settings.
// When a value is provided, it is returned as-is and may need further resolution
// (name/slug to UUID) via resolveScopeID.
func resolveEnvScope(cmd *cobra.Command, settings *config.Settings) (hubScopeTarget, error) {
	scopeSet := cmd.Flags().Changed("scope")
	projectSet := cmd.Flags().Changed("project")
	brokerSet := cmd.Flags().Changed("broker")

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
	if setCount > 1 {
		return hubScopeTarget{}, newUsageError("cannot specify more than one of --scope, --project, and --broker")
	}

	if scopeSet {
		switch envScope {
		case "hub":
			return hubScopeTarget{scope: "hub"}, nil
		case "user", "":
			return hubScopeTarget{scope: "user"}, nil
		default:
			return hubScopeTarget{}, newUsageError("invalid --scope value %q: must be 'hub' or 'user'", envScope)
		}
	}

	if projectSet {
		projectVal := envProjectScope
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
		brokerVal := envBrokerScope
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

// resolveScopeID resolves a scope ID that may be a human-friendly name or slug
// into a UUID by querying the hub API. If the scopeID is already a valid UUID
// or is empty, it is returned unchanged. uat is as for
// resolveProjectByNameOrID.
func resolveScopeID(ctx context.Context, client hubclient.Client, scope, scopeID string, uat bool) (string, error) {
	if scopeID == "" {
		return scopeID, nil
	}
	// Already a UUID — no resolution needed
	if _, err := uuid.Parse(scopeID); err == nil {
		return scopeID, nil
	}
	switch scope {
	case "project":
		project, err := resolveProjectByNameOrID(ctx, client, scopeID, uat)
		if err != nil {
			return "", err
		}
		return project.ID, nil
	case "runtime_broker":
		broker, err := resolveBrokerByNameOrID(ctx, client, scopeID)
		if err != nil {
			return "", err
		}
		return broker.ID, nil
	case "agent":
		return resolveAgentScopeID(ctx, client, nil, uat, scopeID, os.Stderr)
	}
	return scopeID, nil
}

// resolveAgentScopeID resolves an agent name, slug, or ID to its UUID.
// When a project can be inferred from settings/context, resolution is scoped
// to that project (paginating through all agents in the project); otherwise
// it warns to errOut, paginates across all accessible agents, and detects
// same-name ambiguity.
func resolveAgentScopeID(ctx context.Context, client hubclient.Client, settings *config.Settings, uat bool, agentRef string, errOut io.Writer) (string, error) {
	if _, err := uuid.Parse(agentRef); err == nil {
		return agentRef, nil
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	agentSvc := client.Agents()
	if projRef, _, err := inferScopeProject(settings); err == nil && projRef != "" {
		if proj, perr := resolveProjectByNameOrID(ctx, client, projRef, uat); perr == nil && proj != nil && proj.ID != "" {
			agentSvc = client.ProjectAgents(proj.ID)
		} else if perr != nil {
			_, _ = fmt.Fprintf(errOut, "Warning: could not resolve inferred project %q (%v); resolving agent %q across all accessible projects\n", projRef, perr, agentRef)
		} else {
			_, _ = fmt.Fprintf(errOut, "Warning: inferred project %q returned no project ID; resolving agent %q across all accessible projects\n", projRef, agentRef)
		}
	} else {
		_, _ = fmt.Fprintf(errOut, "Warning: no project context found; resolving agent %q across all accessible projects\n", agentRef)
	}
	agent, err := resolveReferenceAgent(ctx, agentSvc, agentRef)
	if err != nil {
		return "", err
	}
	return agent.ID, nil
}

func runEnvSet(cmd *cobra.Command, args []string) error {
	var key, value string

	if len(args) == 1 {
		// Single argument: expect KEY=VALUE format
		parts := strings.SplitN(args[0], "=", 2)
		if len(parts) != 2 {
			return newUsageError("invalid format: expected KEY=VALUE or KEY VALUE")
		}
		key = parts[0]
		value = parts[1]
	} else {
		// Two arguments: KEY VALUE
		key = args[0]
		value = args[1]
	}

	// Validate key
	if key == "" {
		return newUsageError("key cannot be empty")
	}
	if strings.ContainsAny(key, "= \t\n") {
		return newUsageError("key cannot contain spaces, tabs, newlines, or '='")
	}

	client, scope, scopeID, ctx, cancel, err := resolveHubScopeForWrite(cmd, resolveEnvScope)
	if err != nil {
		return err
	}
	defer cancel()

	// Validate --always and --as-needed are mutually exclusive
	if envAlways && envAsNeeded {
		return newUsageError("--always and --as-needed are mutually exclusive")
	}

	// Determine injection mode
	injectionMode := ""
	if envAlways {
		injectionMode = "always"
	} else if envAsNeeded {
		injectionMode = "as_needed"
	}
	// If neither is set, leave empty to let the server default to "as_needed"

	// When --secret flag is set, redirect to the Secret API instead of Env API
	if envSecret {
		secretReq := &hubclient.SetSecretRequest{
			Value:         value,
			Encoding:      "raw", // plaintext from CLI; server defaults to base64-decode without this
			Scope:         scope,
			ScopeID:       scopeID,
			InjectionMode: injectionMode,
			Type:          "environment",
			Target:        key,
		}

		secretResp, err := client.Secrets().Set(ctx, key, secretReq)
		if err != nil {
			return fmt.Errorf("failed to set secret: %w", err)
		}

		action := "Updated"
		if secretResp.Created {
			action = "Created"
		}

		// Build annotation string
		annotations := " (secret)"
		if secretResp.Secret != nil {
			if secretResp.Secret.InjectionMode == "always" {
				annotations += " (always)"
			} else {
				annotations += " (as-needed)"
			}
		}

		fmt.Printf("%s %s=******** (scope: %s)%s\n", action, key, scope, annotations)
		return nil
	}

	req := &hubclient.SetEnvRequest{
		Value:         value,
		Scope:         scope,
		ScopeID:       scopeID,
		InjectionMode: injectionMode,
		Secret:        envSecret,
	}

	resp, err := client.Env().Set(ctx, key, req)
	if err != nil {
		return fmt.Errorf("failed to set environment variable: %w", err)
	}

	displayValue := value
	if resp.EnvVar != nil && resp.EnvVar.Sensitive {
		displayValue = "********"
	}

	action := "Updated"
	if resp.Created {
		action = "Created"
	}

	// Build annotation string
	annotations := ""
	if resp.EnvVar != nil {
		if resp.EnvVar.InjectionMode == "always" {
			annotations += " (always)"
		} else {
			annotations += " (as-needed)"
		}
	}

	fmt.Printf("%s %s=%s (scope: %s)%s\n", action, key, displayValue, scope, annotations)

	return nil
}

func runEnvGet(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return runEnvList(cmd, nil)
	}

	client, scope, scopeID, ctx, cancel, err := resolveHubScope(cmd, resolveEnvScope)
	if err != nil {
		return err
	}
	defer cancel()

	key := args[0]
	opts := &hubclient.EnvScopeOptions{
		Scope:   scope,
		ScopeID: scopeID,
	}

	envVar, err := client.Env().Get(ctx, key, opts)
	if err != nil {
		return fmt.Errorf("failed to get environment variable: %w", err)
	}

	if wantJSON(envOutputJSON) {
		return outputJSON(newEnvVarOutput(envVar))
	}

	if envVar.Sensitive {
		fmt.Printf("%s=****** (sensitive, scope: %s)%s\n", envVar.Key, envVar.Scope, formatEnvAnnotations(envVar))
	} else {
		fmt.Printf("%s=%s%s\n", envVar.Key, envVar.Value, formatEnvAnnotations(envVar))
	}
	return nil
}

func runEnvList(cmd *cobra.Command, _ []string) error {
	client, scope, scopeID, ctx, cancel, err := resolveHubScope(cmd, resolveEnvScope)
	if err != nil {
		return err
	}
	defer cancel()

	opts := &hubclient.ListEnvOptions{
		Scope:   scope,
		ScopeID: scopeID,
	}

	resp, err := client.Env().List(ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to list environment variables: %w", err)
	}

	if wantJSON(envOutputJSON) {
		listScope := resp.Scope
		if listScope == "" {
			listScope = scope
		}
		return outputJSON(newEnvListOutput(listScope, resp.ScopeID, resp.EnvVars))
	}

	if len(resp.EnvVars) == 0 {
		fmt.Printf("No environment variables found (scope: %s)\n", scope)
		return nil
	}

	fmt.Printf("Environment variables (scope: %s):\n", scope)
	for _, v := range resp.EnvVars {
		if v.Sensitive {
			fmt.Printf("  %s=****** (sensitive)%s\n", v.Key, formatEnvAnnotations(&v))
		} else {
			fmt.Printf("  %s=%s%s\n", v.Key, v.Value, formatEnvAnnotations(&v))
		}
	}

	return nil
}

// envVarOutput is the JSON shape of one env var in "scion hub env get"
// and "scion hub env list". It keeps the field names of the Hub record
// and their omitempty rules so existing readers keep working. The one
// change is Value: it is always present for a non-sensitive variable,
// even when empty, and left out for a sensitive one, as in the text
// output.
type envVarOutput struct {
	ID            string    `json:"id"`
	Key           string    `json:"key"`
	Value         *string   `json:"value,omitempty"`
	Scope         string    `json:"scope"`
	ScopeID       string    `json:"scopeId"`
	Description   string    `json:"description,omitempty"`
	Sensitive     bool      `json:"sensitive,omitempty"`
	InjectionMode string    `json:"injectionMode,omitempty"`
	Secret        bool      `json:"secret,omitempty"`
	Created       time.Time `json:"created"`
	Updated       time.Time `json:"updated"`
	CreatedBy     string    `json:"createdBy,omitempty"`
}

// envListOutput is the JSON shape of "scion hub env list". It keeps the
// top-level fields of the Hub list response. Scope is taken from the
// response and falls back to the scope the command asked for.
type envListOutput struct {
	EnvVars []envVarOutput `json:"envVars"`
	Scope   string         `json:"scope"`
	ScopeID string         `json:"scopeId"`
}

func newEnvVarOutput(v *hubclient.EnvVar) envVarOutput {
	out := envVarOutput{
		ID:            v.ID,
		Key:           v.Key,
		Scope:         v.Scope,
		ScopeID:       v.ScopeID,
		Description:   v.Description,
		Sensitive:     v.Sensitive,
		InjectionMode: v.InjectionMode,
		Secret:        v.Secret,
		Created:       v.Created,
		Updated:       v.Updated,
		CreatedBy:     v.CreatedBy,
	}
	if !v.Sensitive {
		value := v.Value
		out.Value = &value
	}
	return out
}

func newEnvListOutput(scope, scopeID string, vars []hubclient.EnvVar) envListOutput {
	out := envListOutput{
		EnvVars: make([]envVarOutput, 0, len(vars)),
		Scope:   scope,
		ScopeID: scopeID,
	}
	for i := range vars {
		out.EnvVars = append(out.EnvVars, newEnvVarOutput(&vars[i]))
	}
	return out
}

// formatEnvAnnotations builds an annotation string for injection mode and secret status.
func formatEnvAnnotations(v *hubclient.EnvVar) string {
	var parts []string
	switch v.InjectionMode {
	case "always":
		parts = append(parts, "always")
	case "as_needed":
		parts = append(parts, "as-needed")
	}
	if v.Secret {
		parts = append(parts, "secret")
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func runEnvClear(cmd *cobra.Command, args []string) error {
	key := args[0]

	client, scope, scopeID, ctx, cancel, err := resolveHubScopeForWrite(cmd, resolveEnvScope)
	if err != nil {
		return err
	}
	defer cancel()

	opts := &hubclient.EnvScopeOptions{
		Scope:   scope,
		ScopeID: scopeID,
	}

	if err := client.Env().Delete(ctx, key, opts); err != nil {
		return fmt.Errorf("failed to delete environment variable: %w", err)
	}

	fmt.Printf("Deleted %s (scope: %s)\n", key, scope)
	return nil
}
