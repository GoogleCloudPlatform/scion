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
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

const brokerSettingsConflictMessage = "broker settings were modified concurrently; retry the command"

var brokerSAMappingsReplace bool

var brokerSAMappingsCmd = &cobra.Command{
	Use:   "sa-mappings",
	Short: "Manage Hub-managed Kubernetes ServiceAccount mappings for a Runtime Broker",
	Long: `View and edit Hub-managed GCP Service Account (GSA) to Kubernetes ServiceAccount (KSA)
mappings for a Kubernetes Runtime Broker.

Hub-managed mappings take effect on subsequent agent create, start, and restart
dispatches without restarting the broker, and override host-file
runtime_target.kubernetes_service_account_mappings entries for the same GSA.`,
}

var brokerSAMappingsListCmd = &cobra.Command{
	Use:   "list <broker>",
	Short: "List Hub-managed Kubernetes ServiceAccount mappings for a broker",
	Args:  cobra.ExactArgs(1),
	RunE:  runBrokerSAMappingsList,
}

var brokerSAMappingsSetCmd = &cobra.Command{
	Use:   "set <broker> <gsa-email>=<ksa-name> [<gsa-email>=<ksa-name> ...]",
	Short: "Add or update Hub-managed Kubernetes ServiceAccount mappings for a broker",
	Long: `Add or update one or more GSA-to-KSA mappings on a Kubernetes Runtime Broker.

By default, specified mappings are merged onto existing Hub-managed mappings.
Pass --replace to replace the entire mapping set instead.`,
	Args: cobra.MinimumNArgs(2),
	RunE: runBrokerSAMappingsSet,
}

var brokerSAMappingsUnsetCmd = &cobra.Command{
	Use:   "unset <broker> <gsa-email> [<gsa-email> ...]",
	Short: "Remove one or more Hub-managed Kubernetes ServiceAccount mappings from a broker",
	Args:  cobra.MinimumNArgs(2),
	RunE:  runBrokerSAMappingsUnset,
}

var brokerSAMappingsClearCmd = &cobra.Command{
	Use:   "clear <broker>",
	Short: "Remove all Hub-managed Kubernetes ServiceAccount mappings from a broker",
	Args:  cobra.ExactArgs(1),
	RunE:  runBrokerSAMappingsClear,
}

func init() {
	brokerCmd.AddCommand(brokerSAMappingsCmd)
	brokerSAMappingsCmd.AddCommand(brokerSAMappingsListCmd)
	brokerSAMappingsCmd.AddCommand(brokerSAMappingsSetCmd)
	brokerSAMappingsCmd.AddCommand(brokerSAMappingsUnsetCmd)
	brokerSAMappingsCmd.AddCommand(brokerSAMappingsClearCmd)

	brokerSAMappingsSetCmd.Flags().BoolVar(&brokerSAMappingsReplace, "replace", false, "Replace all existing Hub-managed mappings instead of merging")
}

type brokerSAMappingsJSONOutput struct {
	BrokerID                         string            `json:"brokerId"`
	Revision                         int64             `json:"revision"`
	KubernetesServiceAccountMappings map[string]string `json:"kubernetesServiceAccountMappings"`
}

func newBrokerSAMappingsHubClient() (hubclient.Client, error) {
	resolvedPath, _, err := config.ResolveProjectPath(projectPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve project path: %w", err)
	}
	settings, err := config.LoadSettings(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load settings: %w", err)
	}
	return getHubClient(settings)
}

func brokerSettingsClient(client hubclient.Client) (hubclient.RuntimeBrokerSettingsGetter, hubclient.RuntimeBrokerSettingsPatcher, error) {
	getter, ok := client.RuntimeBrokers().(hubclient.RuntimeBrokerSettingsGetter)
	if !ok {
		return nil, nil, fmt.Errorf("hub client does not support reading runtime broker settings")
	}
	patcher, ok := client.RuntimeBrokers().(hubclient.RuntimeBrokerSettingsPatcher)
	if !ok {
		return nil, nil, fmt.Errorf("hub client does not support patching runtime broker settings")
	}
	return getter, patcher, nil
}

func parseSAMappingArgs(args []string) (map[string]string, error) {
	parsed := make(map[string]string, len(args))
	for _, arg := range args {
		gsa, ksa, ok := strings.Cut(arg, "=")
		if !ok {
			return nil, fmt.Errorf("invalid mapping %q: expected <gsa-email>=<ksa-name>", arg)
		}
		if _, dup := parsed[gsa]; dup {
			return nil, fmt.Errorf("duplicate GSA email %q in arguments", gsa)
		}
		parsed[gsa] = ksa
	}
	return parsed, nil
}

func nonNilMappings(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func writeSAMappingsJSON(out io.Writer, brokerID string, resp *hubclient.RuntimeBrokerSettings) error {
	id := resp.BrokerID
	if id == "" {
		id = brokerID
	}
	return writeJSONTo(out, brokerSAMappingsJSONOutput{
		BrokerID:                         id,
		Revision:                         resp.Revision,
		KubernetesServiceAccountMappings: nonNilMappings(resp.Settings.KubernetesServiceAccountMappings),
	})
}

func writeSAMappingsTable(out io.Writer, mappings map[string]string) error {
	if len(mappings) == 0 {
		_, err := fmt.Fprintln(out, "No Hub-managed Kubernetes ServiceAccount mappings configured.")
		return err
	}
	keys := make([]string, 0, len(mappings))
	for k := range mappings {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "GSA EMAIL\tKSA NAME")
	for _, k := range keys {
		_, _ = fmt.Fprintf(tw, "%s\t%s\n", k, mappings[k])
	}
	return tw.Flush()
}

func runBrokerSAMappingsList(cmd *cobra.Command, args []string) error {
	client, err := newBrokerSAMappingsHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	return runBrokerSAMappingsListWithClient(ctx, cmd.OutOrStdout(), client, args[0])
}

func runBrokerSAMappingsListWithClient(ctx context.Context, out io.Writer, client hubclient.Client, brokerNameOrID string) error {
	getter, _, err := brokerSettingsClient(client)
	if err != nil {
		return err
	}
	broker, err := resolveBrokerByNameOrID(ctx, client, brokerNameOrID)
	if err != nil {
		return err
	}
	settingsResp, err := getter.GetSettings(ctx, broker.ID)
	if err != nil {
		return err
	}
	if isJSONOutput() {
		return writeSAMappingsJSON(out, broker.ID, settingsResp)
	}
	return writeSAMappingsTable(out, settingsResp.Settings.KubernetesServiceAccountMappings)
}

func runBrokerSAMappingsSet(cmd *cobra.Command, args []string) error {
	parsed, err := parseSAMappingArgs(args[1:])
	if err != nil {
		return err
	}
	if err := config.ValidateKubernetesServiceAccountMappings(parsed); err != nil {
		return err
	}

	client, err := newBrokerSAMappingsHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	return runBrokerSAMappingsSetWithClient(ctx, cmd.OutOrStdout(), client, args[0], parsed, brokerSAMappingsReplace)
}

func runBrokerSAMappingsSetWithClient(ctx context.Context, out io.Writer, client hubclient.Client, brokerNameOrID string, parsed map[string]string, replace bool) error {
	if err := config.ValidateKubernetesServiceAccountMappings(parsed); err != nil {
		return err
	}
	getter, patcher, err := brokerSettingsClient(client)
	if err != nil {
		return err
	}
	broker, err := resolveBrokerByNameOrID(ctx, client, brokerNameOrID)
	if err != nil {
		return err
	}
	current, err := getter.GetSettings(ctx, broker.ID)
	if err != nil {
		return err
	}

	next := make(map[string]string, len(parsed))
	if !replace {
		for k, v := range current.Settings.KubernetesServiceAccountMappings {
			next[k] = v
		}
	}
	for k, v := range parsed {
		next[k] = v
	}

	updated, err := patcher.PatchSettings(ctx, broker.ID, map[string]any{
		"kubernetesServiceAccountMappings": next,
	}, current.Revision)
	if err != nil {
		if apiclient.IsConflictError(err) {
			return fmt.Errorf("%s", brokerSettingsConflictMessage)
		}
		return err
	}
	if isJSONOutput() {
		return writeSAMappingsJSON(out, broker.ID, updated)
	}
	return writeSAMappingsTable(out, updated.Settings.KubernetesServiceAccountMappings)
}

func runBrokerSAMappingsUnset(cmd *cobra.Command, args []string) error {
	client, err := newBrokerSAMappingsHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	return runBrokerSAMappingsUnsetWithClient(ctx, cmd.OutOrStdout(), client, args[0], args[1:])
}

func runBrokerSAMappingsUnsetWithClient(ctx context.Context, out io.Writer, client hubclient.Client, brokerNameOrID string, gsaEmails []string) error {
	getter, patcher, err := brokerSettingsClient(client)
	if err != nil {
		return err
	}
	broker, err := resolveBrokerByNameOrID(ctx, client, brokerNameOrID)
	if err != nil {
		return err
	}
	current, err := getter.GetSettings(ctx, broker.ID)
	if err != nil {
		return err
	}

	existing := current.Settings.KubernetesServiceAccountMappings
	toRemove := make(map[string]struct{}, len(gsaEmails))
	for _, gsa := range gsaEmails {
		if _, ok := existing[gsa]; !ok {
			return fmt.Errorf("mapping for GSA %q is not configured on broker %q", gsa, broker.Name)
		}
		toRemove[gsa] = struct{}{}
	}

	next := make(map[string]string, len(existing))
	for k, v := range existing {
		if _, remove := toRemove[k]; !remove {
			next[k] = v
		}
	}

	updated, err := patcher.PatchSettings(ctx, broker.ID, map[string]any{
		"kubernetesServiceAccountMappings": next,
	}, current.Revision)
	if err != nil {
		if apiclient.IsConflictError(err) {
			return fmt.Errorf("%s", brokerSettingsConflictMessage)
		}
		return err
	}
	if isJSONOutput() {
		return writeSAMappingsJSON(out, broker.ID, updated)
	}
	return writeSAMappingsTable(out, updated.Settings.KubernetesServiceAccountMappings)
}

func runBrokerSAMappingsClear(cmd *cobra.Command, args []string) error {
	client, err := newBrokerSAMappingsHubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	return runBrokerSAMappingsClearWithClient(ctx, cmd.OutOrStdout(), client, args[0])
}

func runBrokerSAMappingsClearWithClient(ctx context.Context, out io.Writer, client hubclient.Client, brokerNameOrID string) error {
	getter, patcher, err := brokerSettingsClient(client)
	if err != nil {
		return err
	}
	broker, err := resolveBrokerByNameOrID(ctx, client, brokerNameOrID)
	if err != nil {
		return err
	}
	current, err := getter.GetSettings(ctx, broker.ID)
	if err != nil {
		return err
	}

	updated, err := patcher.PatchSettings(ctx, broker.ID, map[string]any{
		"kubernetesServiceAccountMappings": map[string]string{},
	}, current.Revision)
	if err != nil {
		if apiclient.IsConflictError(err) {
			return fmt.Errorf("%s", brokerSettingsConflictMessage)
		}
		return err
	}
	if isJSONOutput() {
		return writeSAMappingsJSON(out, broker.ID, updated)
	}
	_, err = fmt.Fprintf(out, "Cleared Hub-managed Kubernetes ServiceAccount mappings for broker %q (%s).\n", broker.Name, broker.ID)
	return err
}
