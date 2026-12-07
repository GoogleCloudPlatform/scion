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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
)

var (
	adminSettingsResetSection string
	adminSettingsResetDB      string
	adminSettingsResetConfig  string
)

var adminSettingsCmd = &cobra.Command{
	Use:   "settings",
	Short: "Break-glass Hub settings operations",
	Long: `Break-glass operations on stored Hub settings (hub_settings) via direct
database access when normal Web UI or Admin API access is unavailable.`,
}

var adminSettingsResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Delete a managed Hub settings row so seed values apply on next boot (break-glass)",
	Long: `Delete a managed section row from the hub_settings table by connecting
directly to the database, so seed values (SCION_SEED_* / settings.yaml) apply
on the next Hub restart.

This is a break-glass recovery command for situations where a saved access
configuration (for example authorized_domains or user_access_mode) has locked
out operators from signing in.

Examples:
  # Reset the managed access section using config-derived database connection
  scion admin settings reset --section access

  # Reset with an explicit database URL
  scion admin settings reset --section access --db postgres://user:pass@host:5432/db

  # Reset with a specific config file
  scion admin settings reset --section access --config /path/to/server.yaml`,
	RunE: runAdminSettingsReset,
}

func init() {
	adminSettingsCmd.AddCommand(adminSettingsResetCmd)
	adminCmd.AddCommand(adminSettingsCmd)

	adminSettingsResetCmd.Flags().StringVar(&adminSettingsResetSection, "section", "", "Settings section to reset (required; supported: access)")
	adminSettingsResetCmd.Flags().StringVar(&adminSettingsResetDB, "db", "", "Database URL/path (overrides config)")
	adminSettingsResetCmd.Flags().StringVar(&adminSettingsResetConfig, "config", "", "Path to server configuration file")

	_ = adminSettingsResetCmd.MarkFlagRequired("section")
}

func runAdminSettingsReset(cmd *cobra.Command, _ []string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	out := cmd.OutOrStdout()
	section := strings.TrimSpace(strings.ToLower(adminSettingsResetSection))
	if section == "" {
		return newUsageError("--section is required")
	}
	if section != "access" {
		return newUsageError("unsupported --section %q: only \"access\" is supported for break-glass reset", section)
	}

	s, err := openAdminRecoveryStore(ctx, adminSettingsResetConfig, adminSettingsResetDB, out)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	return resetAdminSettingsSection(ctx, s, section, out)
}

// resetAdminSettingsSection deletes the managed hub_settings row for section
// so seed values (SCION_SEED_* / settings.yaml) apply on the next Hub boot.
func resetAdminSettingsSection(ctx context.Context, s store.Store, section string, out io.Writer) error {
	section = strings.TrimSpace(strings.ToLower(section))
	if section != "access" {
		return newUsageError("unsupported --section %q: only \"access\" is supported for break-glass reset", section)
	}
	st, ok := s.(store.HubSettingStore)
	if !ok {
		return fmt.Errorf("database store does not support hub_settings")
	}

	row, err := st.GetHubSetting(ctx, section)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_, _ = fmt.Fprintf(out, "No stored %q settings row found in the database. Seed values already apply on next boot.\n", section)
			return nil
		}
		return fmt.Errorf("failed to read %q settings row: %w", section, err)
	}
	if row.Origin == "seeded" && row.UpdatedBy == "seed" {
		_, _ = fmt.Fprintf(out, "Settings section %q is already seeded (not managed). No action taken.\n", section)
		return nil
	}

	if err := st.DeleteHubSetting(ctx, section); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_, _ = fmt.Fprintf(out, "No stored %q settings row found in the database. Seed values already apply on next boot.\n", section)
			return nil
		}
		return fmt.Errorf("failed to delete %q settings row: %w", section, err)
	}

	_, _ = fmt.Fprintf(out, "Deleted managed %q settings row from the database. Seed values (SCION_SEED_* / settings.yaml) will apply on next Hub restart.\n", section)
	return nil
}
