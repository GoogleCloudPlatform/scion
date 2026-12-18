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
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/spf13/cobra"
)

type adminSystemOneUpdateFlags struct {
	model            string
	endpoint         string
	location         string
	authScopes       []string
	quotaProject     string
	secretName       string
	secretScope      string
	keyFile          string
	keyStdin         bool
	options          []string
	clearOptions     bool
	maxInFlight      int
	ratePerSec       float64
	maxInputTokens   int
	callTimeout      string
	enabled          bool
	expectedRevision int64
}

var adminSystemOneUpdateOpts adminSystemOneUpdateFlags

var adminSystemOneInstanceUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update a Hub System One provider instance",
	Long: `Update mutable configuration or rotate credentials in place on an existing
Hub System One provider instance (PATCH /api/v1/admin/system-one/instances/{name}).

Only flags explicitly provided are modified; omitted fields preserve their
stored values. Instance name, adapter, and authentication mode are immutable
after creation.

In-place credential updates (within the instance's existing auth mode):
  - Owned API-key instances: pass the new API key ONLY via --key-stdin or
    --key-file <path|->. Passing secret values via positional arguments, flags,
    or process environment variables is refused.
  - Named-secret instances: update --secret-name and/or --secret-scope.
  - google_access_token (ADC) instances: update --auth-scope (repeatable,
    replaces stored scopes) and/or --quota-project (pass "" to clear).

Use --expected-revision for optimistic concurrency control (returns 409 Conflict
if the stored revision changed).

Examples:
  # Update model and concurrency limit
  scion admin system-one instance update typesafe-main \
    --model jev-1.15.0 \
    --max-in-flight 16

  # Disable an instance without changing its runtime revision
  scion admin system-one instance update typesafe-main --enabled=false

  # Rotate an owned API key from stdin with optimistic concurrency
  scion admin system-one instance update typesafe-main \
    --key-stdin --expected-revision 2 < /path/to/new-key.txt

  # Change named-secret lookup scope on a gemini_decisions instance
  scion admin system-one instance update gemini-main --secret-scope hub`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return errors.New("instance name is required")
		}
		if len(args) > 1 {
			return fmt.Errorf("accepts 1 argument (<name>), received %d; pass the API key via --key-file or --key-stdin, never on the command line", len(args))
		}
		return nil
	},
	RunE: runAdminSystemOneInstanceUpdate,
}

func init() {
	f := adminSystemOneInstanceUpdateCmd.Flags()
	f.StringVar(&adminSystemOneUpdateOpts.model, "model", "", "Provider model identifier")
	f.StringVar(&adminSystemOneUpdateOpts.endpoint, "endpoint", "", "Provider base HTTPS URL (owned API-key instances only; empty string resets to adapter default)")
	f.StringVar(&adminSystemOneUpdateOpts.location, "location", "", "Provider location or region")
	f.StringArrayVar(&adminSystemOneUpdateOpts.authScopes, "auth-scope", nil, "OAuth2 scope URL for google_access_token instances (repeatable; replaces stored scopes)")
	f.StringVar(&adminSystemOneUpdateOpts.quotaProject, "quota-project", "", "GCP billing/quota project ID for google_access_token instances (empty string clears)")
	f.StringVar(&adminSystemOneUpdateOpts.secretName, "secret-name", "", "Provider-approved named Hub/project secret key (named-secret instances only)")
	f.StringVar(&adminSystemOneUpdateOpts.secretScope, "secret-scope", "", "Named-secret lookup scope: hub, project, or project_or_hub (named-secret instances only)")
	f.StringVar(&adminSystemOneUpdateOpts.keyFile, "key-file", "", "Path to file containing the replacement provider API key (or '-' for stdin)")
	f.BoolVar(&adminSystemOneUpdateOpts.keyStdin, "key-stdin", false, "Read the replacement provider API key from standard input")
	f.StringArrayVar(&adminSystemOneUpdateOpts.options, "option", nil, "Non-secret adapter option as KEY=VALUE (repeatable; replaces stored user-visible options)")
	f.BoolVar(&adminSystemOneUpdateOpts.clearOptions, "clear-options", false, "Clear all stored user-visible adapter options")
	f.IntVar(&adminSystemOneUpdateOpts.maxInFlight, "max-in-flight", 0, "Maximum concurrent evaluations on this instance (0 resets to default)")
	f.Float64Var(&adminSystemOneUpdateOpts.ratePerSec, "rate-per-sec", 0, "Sustained evaluation rate limit per second (0 resets to default)")
	f.IntVar(&adminSystemOneUpdateOpts.maxInputTokens, "max-input-tokens", 0, "Maximum input token ceiling (0 resets to default)")
	f.StringVar(&adminSystemOneUpdateOpts.callTimeout, "call-timeout", "", "Per-call timeout ceiling as a Go duration (empty string resets to default)")
	f.BoolVar(&adminSystemOneUpdateOpts.enabled, "enabled", true, "Enable or disable the instance")
	f.Int64Var(&adminSystemOneUpdateOpts.expectedRevision, "expected-revision", 0, "Require stored instance revision to match before updating")

	adminSystemOneInstanceCmd.AddCommand(adminSystemOneInstanceUpdateCmd)
}

func runAdminSystemOneInstanceUpdate(cmd *cobra.Command, args []string) error {
	name := strings.TrimSpace(args[0])
	if name == "" {
		return errors.New("instance name is required")
	}

	flags := cmd.Flags()
	hasOption := flags.Changed("option")
	hasClearOptions := adminSystemOneUpdateOpts.clearOptions
	if hasOption && hasClearOptions {
		return errors.New("--option and --clear-options are mutually exclusive")
	}

	hasInlineKey := adminSystemOneUpdateOpts.keyStdin || strings.TrimSpace(adminSystemOneUpdateOpts.keyFile) != ""
	hasSecretRef := flags.Changed("secret-name") || flags.Changed("secret-scope")
	hasAuthScope := flags.Changed("auth-scope")
	hasQuotaProject := flags.Changed("quota-project")

	credModes := 0
	if hasInlineKey {
		credModes++
	}
	if hasSecretRef {
		credModes++
	}
	if hasAuthScope || hasQuotaProject {
		credModes++
	}
	if credModes > 1 {
		return errors.New("cannot combine credential flags from different auth modes (--key-stdin/--key-file, --secret-name/--secret-scope, --auth-scope/--quota-project)")
	}

	var req hubclient.UpdateSystemOneInstanceRequest
	var anyMutation bool

	if flags.Changed("model") {
		v := strings.TrimSpace(adminSystemOneUpdateOpts.model)
		req.Model = &v
		anyMutation = true
	}
	if flags.Changed("endpoint") {
		v := strings.TrimSpace(adminSystemOneUpdateOpts.endpoint)
		req.Endpoint = &v
		anyMutation = true
	}
	if flags.Changed("location") {
		v := strings.TrimSpace(adminSystemOneUpdateOpts.location)
		req.Location = &v
		anyMutation = true
	}
	if flags.Changed("enabled") {
		v := adminSystemOneUpdateOpts.enabled
		req.Enabled = &v
		anyMutation = true
	}

	if flags.Changed("max-in-flight") ||
		flags.Changed("rate-per-sec") ||
		flags.Changed("max-input-tokens") ||
		flags.Changed("call-timeout") {
		lim := &hubclient.UpdateSystemOneInstanceLimitsDTO{}
		if flags.Changed("max-in-flight") {
			v := adminSystemOneUpdateOpts.maxInFlight
			lim.MaxInFlight = &v
		}
		if flags.Changed("rate-per-sec") {
			v := adminSystemOneUpdateOpts.ratePerSec
			lim.RatePerSec = &v
		}
		if flags.Changed("max-input-tokens") {
			v := adminSystemOneUpdateOpts.maxInputTokens
			lim.MaxInputTokens = &v
		}
		if flags.Changed("call-timeout") {
			v := strings.TrimSpace(adminSystemOneUpdateOpts.callTimeout)
			lim.CallTimeout = &v
		}
		req.Limits = lim
		anyMutation = true
	}

	var optsMap map[string]string
	if hasOption {
		var err error
		optsMap, err = parseAdminSystemOneKeyValues(adminSystemOneUpdateOpts.options, "--option")
		if err != nil {
			return err
		}
		req.Options = &optsMap
		anyMutation = true
	} else if hasClearOptions {
		empty := map[string]string{}
		req.Options = &empty
		anyMutation = true
	}

	var apiKey string
	if hasInlineKey {
		var err error
		apiKey, err = readAdminSystemOneAPIKey(cmd, adminSystemOneUpdateOpts.keyFile, adminSystemOneUpdateOpts.keyStdin)
		if err != nil {
			return err
		}
		req.Auth = &hubclient.UpdateSystemOneInstanceAuthRequest{
			APIKey: apiKey,
		}
		anyMutation = true
	}

	if hasSecretRef {
		sr := &hubclient.SystemOneSecretRefDTO{}
		if flags.Changed("secret-name") {
			refName := strings.TrimSpace(adminSystemOneUpdateOpts.secretName)
			if !provider.IsValidSecretRefName(refName) || isReservedCLISystemOneSecretName(refName) {
				return errors.New("invalid --secret-name: must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$ and must not use the reserved System One secret prefix")
			}
			sr.Name = refName
		}
		if flags.Changed("secret-scope") {
			refScope := strings.TrimSpace(adminSystemOneUpdateOpts.secretScope)
			if !provider.IsValidSecretRefScope(refScope) {
				return errors.New("invalid --secret-scope: must be \"hub\", \"project\", or \"project_or_hub\"")
			}
			sr.Scope = refScope
		}
		req.Auth = &hubclient.UpdateSystemOneInstanceAuthRequest{
			SecretRef: sr,
		}
		anyMutation = true
	}

	if hasAuthScope {
		cleanScopes, err := validateAdminSystemOneCLIScopes(adminSystemOneUpdateOpts.authScopes)
		if err != nil {
			return err
		}
		req.Auth = &hubclient.UpdateSystemOneInstanceAuthRequest{
			Scopes: cleanScopes,
		}
		anyMutation = true
	}

	var qp string
	if hasQuotaProject {
		qp = strings.TrimSpace(adminSystemOneUpdateOpts.quotaProject)
		if qp != "" {
			if err := egress.ValidateQuotaProject(qp); err != nil {
				return errors.New("invalid --quota-project: must be a valid GCP project ID (6..30 lowercase letters, digits, or hyphens)")
			}
		}
		if hasOption {
			if optQP, hasOptQP := optsMap[provider.OptionQuotaProject]; hasOptQP && optQP != qp {
				return errors.New("conflicting --quota-project and --option quota_project values")
			}
			if qp != "" {
				if optsMap == nil {
					optsMap = make(map[string]string, 1)
				}
				optsMap[provider.OptionQuotaProject] = qp
			} else {
				delete(optsMap, provider.OptionQuotaProject)
			}
			req.Options = &optsMap
		}
		anyMutation = true
	}

	if flags.Changed("expected-revision") {
		if adminSystemOneUpdateOpts.expectedRevision <= 0 {
			return errors.New("--expected-revision must be a positive integer")
		}
		v := adminSystemOneUpdateOpts.expectedRevision
		req.ExpectedRevision = &v
	}

	if !anyMutation {
		return errors.New("at least one field to update must be specified")
	}

	svc, ctx, cancel, err := systemOneAdminService(cmd, adminSystemOneDefaultTimeout)
	if err != nil {
		return err
	}
	defer cancel()

	// If --quota-project was supplied without --option or --clear-options,
	// preserve any other stored user-visible options by reading the current
	// instance, and default expectedRevision from that read to prevent a
	// concurrent options edit from being silently overwritten.
	if hasQuotaProject && !hasOption && !hasClearOptions {
		existing, getErr := svc.GetInstance(ctx, name)
		if getErr != nil {
			return getErr
		}
		merged := make(map[string]string, len(existing.Options)+1)
		maps.Copy(merged, existing.Options)
		if qp != "" {
			merged[provider.OptionQuotaProject] = qp
		} else {
			delete(merged, provider.OptionQuotaProject)
		}
		req.Options = &merged
		if req.ExpectedRevision == nil && existing.Revision > 0 {
			rev := existing.Revision
			req.ExpectedRevision = &rev
		}
	} else if hasQuotaProject && hasClearOptions && qp != "" {
		merged := map[string]string{provider.OptionQuotaProject: qp}
		req.Options = &merged
	}

	inst, err := svc.UpdateInstance(ctx, name, &req)
	if err != nil {
		return redactSecretFromError(err, apiKey)
	}

	if isJSONOutput() {
		return writeJSONTo(cmd.OutOrStdout(), inst)
	}

	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "Updated System One instance %s (revision %d)\n", inst.Name, inst.Revision)
	_, _ = fmt.Fprintf(out, "  ID:       %s\n", inst.ID)
	_, _ = fmt.Fprintf(out, "  Adapter:  %s\n", inst.Adapter)
	if inst.Model != "" {
		_, _ = fmt.Fprintf(out, "  Model:    %s\n", inst.Model)
	}
	_, _ = fmt.Fprintf(out, "  Endpoint: %s\n", inst.Endpoint)
	if inst.Location != "" {
		_, _ = fmt.Fprintf(out, "  Location: %s\n", inst.Location)
	}
	_, _ = fmt.Fprintf(out, "  Enabled:  %t\n", inst.Enabled)
	if inst.Auth.Kind != "" {
		_, _ = fmt.Fprintf(out, "  Auth Kind:       %s\n", inst.Auth.Kind)
	}
	if inst.Auth.SecretName != "" {
		_, _ = fmt.Fprintf(out, "  Secret:   %s\n", inst.Auth.SecretName)
	}
	if inst.Auth.SecretRef != nil {
		_, _ = fmt.Fprintf(out, "  Secret Ref:      %s (scope: %s)\n", inst.Auth.SecretRef.Name, inst.Auth.SecretRef.Scope)
	}
	if len(inst.Auth.Scopes) > 0 {
		_, _ = fmt.Fprintf(out, "  Scopes:          %s\n", strings.Join(inst.Auth.Scopes, ", "))
	}
	if inst.Auth.QuotaProject != "" {
		_, _ = fmt.Fprintf(out, "  Quota Project:   %s\n", inst.Auth.QuotaProject)
	} else if inst.Auth.Kind == string(provider.AuthKindGoogleAccessToken) {
		_, _ = fmt.Fprintf(out, "  Quota Project:   %s\n", provider.FormatQuotaProjectProvenance(inst.Options[provider.OptionQuotaProject]))
	}
	_, _ = fmt.Fprintf(out, "  Updated:  %s\n", clitime.Format(inst.UpdatedAt, clitime.Full))
	return nil
}
