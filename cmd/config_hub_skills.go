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
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var configHubSkillsCmd = &cobra.Command{
	Use:   "skills",
	Short: "Manage Hub-level injected skills",
	Long: `View and modify the list of skills automatically injected into every agent
provisioned by the Hub.

The Hub maintains two lists:
  - system:       platform skills seeded by the Hub binary (read-only)
  - user_defined: admin-managed skills editable with add, remove, and set

Hub-scope injected skills have the lowest precedence when merged with user,
project, and template skills (template > project > user > hub).

Examples:
  scion config hub skills list
  scion config hub skills add skill://org-guidelines --as guidelines --optional
  scion config hub skills remove skill://org-guidelines
  scion config hub skills set skill://skill-a skill://skill-b
  scion config hub skills set --file skills.yaml
  scion config hub skills set --clear`,
}

var configHubSkillsListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List Hub-level injected skills",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubSkillsList(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var configHubSkillsAddCmd = &cobra.Command{
	Use:   "add <uri>",
	Short: "Add a skill to the Hub user_defined injected-skills list",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		as, err := cmd.Flags().GetString("as")
		if err != nil {
			return err
		}
		optional, err := cmd.Flags().GetBool("optional")
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubSkillsAdd(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], as, optional)
	},
}

var configHubSkillsRemoveCmd = &cobra.Command{
	Use:     "remove <uri>",
	Aliases: []string{"rm", "delete"},
	Short:   "Remove a skill from the Hub user_defined injected-skills list",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubSkillsRemove(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0])
	},
}

var configHubSkillsSetCmd = &cobra.Command{
	Use:   "set [uri ...]",
	Short: "Replace the entire Hub user_defined injected-skills list",
	Long: `Replace the admin-managed user_defined list of Hub injected skills atomically.
System skills are preserved by the Hub.

Provide either one or more skill URIs as arguments, --file <path> (or "-" for
stdin) containing a YAML/JSON list of skill references (or an object with a
user_defined key), or --clear to empty the list.

Examples:
  scion config hub skills set skill://skill-a skill://skill-b
  scion config hub skills set --file hub-skills.yaml
  scion config hub skills set --clear`,
	RunE: func(cmd *cobra.Command, args []string) error {
		filePath, err := cmd.Flags().GetString("file")
		if err != nil {
			return err
		}
		clearFlag, err := cmd.Flags().GetBool("clear")
		if err != nil {
			return err
		}
		refs, err := parseHubSkillsSetInput(args, filePath, clearFlag, cmd.InOrStdin(), cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubSkillsSet(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr(), refs)
	},
}

func init() {
	configHubCmd.AddCommand(configHubSkillsCmd)
	configHubSkillsCmd.AddCommand(configHubSkillsListCmd)
	configHubSkillsCmd.AddCommand(configHubSkillsAddCmd)
	configHubSkillsCmd.AddCommand(configHubSkillsRemoveCmd)
	configHubSkillsCmd.AddCommand(configHubSkillsSetCmd)

	configHubSkillsAddCmd.Flags().String("as", "", "Alias for the skill")
	configHubSkillsAddCmd.Flags().Bool("optional", false, "Mark the skill as optional (failure does not abort provisioning)")

	configHubSkillsSetCmd.Flags().String("file", "", "YAML or JSON file containing user_defined skill references (\"-\" for stdin)")
	configHubSkillsSetCmd.Flags().Bool("clear", false, "Clear all user_defined injected skills")
}

func runConfigHubSkillsList(ctx context.Context, svc hubclient.AdminSettingsService, out, errw io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	setting, err := svc.GetHubInjectedSkills(ctx)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	return writeHubInjectedSkills(out, format, setting)
}

func runConfigHubSkillsAdd(ctx context.Context, svc hubclient.AdminSettingsService, out, errw io.Writer, rawURI, as string, optional bool) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	normalized, err := api.NormalizeSkillURI(rawURI)
	if err != nil {
		return newUsageError("invalid skill URI: %w", err)
	}
	if normalized != rawURI {
		_, _ = fmt.Fprintf(errw, "Note: URI transformed -> %s\n", normalized)
	}

	current, err := svc.GetHubInjectedSkills(ctx)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	if current == nil {
		return fmt.Errorf("hub returned an empty injected skills setting")
	}
	for _, sysRef := range current.System {
		if sysRef.URI == normalized {
			return fmt.Errorf("skill %q is already present in hub system injected skills", normalized)
		}
	}
	for _, ref := range current.UserDefined {
		if ref.URI == normalized {
			return fmt.Errorf("skill %q is already in hub user_defined injected skills", normalized)
		}
	}

	next := append(append([]api.SkillReference(nil), current.UserDefined...), api.SkillReference{
		URI:      normalized,
		As:       as,
		Optional: optional,
	})
	updated, err := svc.UpdateHubInjectedSkills(ctx, next)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	if format != "" {
		return writeStructured(out, format, updated)
	}
	_, _ = fmt.Fprintf(out, "Added hub injected skill: %s\n", normalized)
	return nil
}

func runConfigHubSkillsRemove(ctx context.Context, svc hubclient.AdminSettingsService, out, errw io.Writer, rawURI string) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	target := rawURI
	if normalized, normErr := api.NormalizeSkillURI(rawURI); normErr == nil {
		target = normalized
	}

	current, err := svc.GetHubInjectedSkills(ctx)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	if current == nil {
		return fmt.Errorf("hub returned an empty injected skills setting")
	}

	next := make([]api.SkillReference, 0, len(current.UserDefined))
	removed := false
	for _, ref := range current.UserDefined {
		if !removed && (ref.URI == target || ref.URI == rawURI) {
			removed = true
			continue
		}
		next = append(next, ref)
	}
	if !removed {
		for _, sysRef := range current.System {
			if sysRef.URI == target || sysRef.URI == rawURI {
				return fmt.Errorf("skill %q is a read-only system skill and cannot be removed", sysRef.URI)
			}
		}
		return fmt.Errorf("skill %q not found in hub user_defined injected skills", rawURI)
	}

	updated, err := svc.UpdateHubInjectedSkills(ctx, next)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	if format != "" {
		return writeStructured(out, format, updated)
	}
	_, _ = fmt.Fprintf(out, "Removed hub injected skill: %s\n", target)
	return nil
}

func runConfigHubSkillsSet(ctx context.Context, svc hubclient.AdminSettingsService, out, errw io.Writer, refs []api.SkillReference) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	updated, err := svc.UpdateHubInjectedSkills(ctx, refs)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	if updated == nil {
		return fmt.Errorf("hub returned an empty injected skills setting")
	}
	if format != "" {
		return writeStructured(out, format, updated)
	}
	if len(updated.UserDefined) == 0 {
		_, _ = fmt.Fprintln(out, "Cleared hub user_defined injected skills.")
		return nil
	}
	_, _ = fmt.Fprintf(out, "Updated hub user_defined injected skills (%d entries).\n", len(updated.UserDefined))
	return nil
}

func parseHubSkillsSetInput(args []string, filePath string, clear bool, stdin io.Reader, errw io.Writer) ([]api.SkillReference, error) {
	sources := 0
	if len(args) > 0 {
		sources++
	}
	if filePath != "" {
		sources++
	}
	if clear {
		sources++
	}
	if sources == 0 {
		return nil, newUsageError("provide one or more skill URIs, --file <path>, or --clear")
	}
	if sources > 1 {
		return nil, newUsageError("use only one of positional skill URIs, --file, or --clear")
	}
	if clear {
		return []api.SkillReference{}, nil
	}

	var refs []api.SkillReference
	if filePath != "" {
		var data []byte
		var err error
		if filePath == "-" {
			data, err = io.ReadAll(stdin)
		} else {
			data, err = os.ReadFile(filePath)
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", filePath, err)
		}
		parsed, err := decodeHubSkillReferences(data)
		if err != nil {
			return nil, newUsageError("parse %s: %w", filePath, err)
		}
		refs = parsed
	} else {
		refs = make([]api.SkillReference, 0, len(args))
		for _, a := range args {
			refs = append(refs, api.SkillReference{URI: a})
		}
	}

	seen := make(map[string]bool, len(refs))
	out := make([]api.SkillReference, 0, len(refs))
	for i, ref := range refs {
		if strings.TrimSpace(ref.URI) == "" {
			return nil, newUsageError("entry %d has an empty skill URI", i)
		}
		normalized, err := api.NormalizeSkillURI(ref.URI)
		if err != nil {
			return nil, newUsageError("entry %d invalid skill URI %q: %w", i, ref.URI, err)
		}
		if normalized != ref.URI {
			_, _ = fmt.Fprintf(errw, "Note: URI transformed -> %s\n", normalized)
		}
		if seen[normalized] {
			return nil, newUsageError("duplicate skill URI %q", normalized)
		}
		seen[normalized] = true
		ref.URI = normalized
		out = append(out, ref)
	}
	return out, nil
}

// decodeHubSkillReferences accepts either a YAML/JSON list of SkillReference
// objects or a mapping with a "user_defined" list (matching GET output).
func decodeHubSkillReferences(data []byte) ([]api.SkillReference, error) {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return nil, err
	}
	if node.Kind == 0 || len(node.Content) == 0 {
		return nil, fmt.Errorf("empty input; expected a list of skill references or an object with user_defined")
	}
	docNode := node.Content[0]
	switch docNode.Kind {
	case yaml.SequenceNode:
		var list []api.SkillReference
		if err := docNode.Decode(&list); err != nil {
			return nil, err
		}
		if list == nil {
			return []api.SkillReference{}, nil
		}
		return list, nil
	case yaml.MappingNode:
		hasUserDefined := false
		for i := 0; i+1 < len(docNode.Content); i += 2 {
			if docNode.Content[i].Value == "user_defined" {
				hasUserDefined = true
				break
			}
		}
		if !hasUserDefined {
			return nil, fmt.Errorf("expected a list of skill references or a mapping containing a \"user_defined\" key")
		}
		var doc struct {
			UserDefined []api.SkillReference `yaml:"user_defined" json:"user_defined"`
		}
		if err := docNode.Decode(&doc); err != nil {
			return nil, err
		}
		if doc.UserDefined == nil {
			return []api.SkillReference{}, nil
		}
		return doc.UserDefined, nil
	default:
		return nil, fmt.Errorf("expected a list of skill references or a mapping containing a \"user_defined\" key")
	}
}

func writeHubInjectedSkills(out io.Writer, format string, setting *api.HubSkillInjectionSetting) error {
	if setting == nil {
		return fmt.Errorf("hub returned an empty injected skills setting")
	}
	if format != "" {
		return writeStructured(out, format, setting)
	}
	if len(setting.System) == 0 && len(setting.UserDefined) == 0 {
		_, _ = fmt.Fprintln(out, "No hub injected skills configured.")
		return nil
	}

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SOURCE\tURI\tALIAS\tOPTIONAL")
	for _, ref := range setting.System {
		_, _ = fmt.Fprintf(w, "system\t%s\t%s\t%v\n", ref.URI, dashIfEmpty(ref.As), ref.Optional)
	}
	for _, ref := range setting.UserDefined {
		_, _ = fmt.Fprintf(w, "user_defined\t%s\t%s\t%v\n", ref.URI, dashIfEmpty(ref.As), ref.Optional)
	}
	return w.Flush()
}
