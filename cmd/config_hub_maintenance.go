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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var configHubMaintenanceCmd = &cobra.Command{
	Use:   "maintenance",
	Short: "Manage Hub maintenance (admin) mode",
	Long: `View and update the Hub's maintenance (admin) mode state and banner message.

Requires a Hub admin login session.

Examples:
  scion config hub maintenance get
  scion config hub maintenance on --message "Scheduled database upgrade"
  scion config hub maintenance off
  scion config hub maintenance set --enabled=true --message "Upgrading"
  scion config hub maintenance set --clear-message`,
}

var configHubMaintenanceGetCmd = &cobra.Command{
	Use:     "get",
	Aliases: []string{"status"},
	Short:   "Show current Hub maintenance mode state",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubMaintenanceGet(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var configHubMaintenanceSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Update Hub maintenance mode state or message",
	Long: `Update Hub maintenance mode enabled state and/or banner message.

At least one of --enabled, --message, or --clear-message must be specified.
Omitted fields keep their current values on the Hub.

Examples:
  scion config hub maintenance set --enabled=true --message "Scheduled upgrade"
  scion config hub maintenance set --enabled=false
  scion config hub maintenance set --clear-message`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		req, err := buildMaintenanceUpdateRequest(cmd, nil)
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubMaintenanceUpdate(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr(), req)
	},
}

var configHubMaintenanceOnCmd = &cobra.Command{
	Use:   "on",
	Short: "Enable Hub maintenance mode",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		enabled := true
		req, err := buildMaintenanceUpdateRequest(cmd, &enabled)
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubMaintenanceUpdate(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr(), req)
	},
}

var configHubMaintenanceOffCmd = &cobra.Command{
	Use:   "off",
	Short: "Disable Hub maintenance mode",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		enabled := false
		req, err := buildMaintenanceUpdateRequest(cmd, &enabled)
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := adminSettingsClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runConfigHubMaintenanceUpdate(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr(), req)
	},
}

func init() {
	configHubCmd.AddCommand(configHubMaintenanceCmd)
	configHubMaintenanceCmd.AddCommand(configHubMaintenanceGetCmd)
	configHubMaintenanceCmd.AddCommand(configHubMaintenanceSetCmd)
	configHubMaintenanceCmd.AddCommand(configHubMaintenanceOnCmd)
	configHubMaintenanceCmd.AddCommand(configHubMaintenanceOffCmd)

	configHubMaintenanceSetCmd.Flags().Bool("enabled", false, "Enable or disable maintenance mode")
	configHubMaintenanceSetCmd.Flags().String("message", "", "Maintenance banner message")
	configHubMaintenanceSetCmd.Flags().Bool("clear-message", false, "Clear the custom maintenance banner message")

	configHubMaintenanceOnCmd.Flags().String("message", "", "Maintenance banner message")
	configHubMaintenanceOnCmd.Flags().Bool("clear-message", false, "Clear the custom maintenance banner message")

	configHubMaintenanceOffCmd.Flags().String("message", "", "Maintenance banner message")
	configHubMaintenanceOffCmd.Flags().Bool("clear-message", false, "Clear the custom maintenance banner message")
}

// buildMaintenanceUpdateRequest builds a maintenance update request from cmd's
// parsed flags. When forcedEnabled is non-nil (for on/off), Enabled is set to
// *forcedEnabled; otherwise --enabled is read when explicitly provided and at
// least one flag must be set.
func buildMaintenanceUpdateRequest(cmd *cobra.Command, forcedEnabled *bool) (*hubclient.UpdateMaintenanceRequest, error) {
	flags := cmd.Flags()
	messageChanged := flags.Changed("message")
	clearMessage, err := flags.GetBool("clear-message")
	if err != nil {
		return nil, err
	}
	if messageChanged && clearMessage {
		return nil, newUsageError("--message and --clear-message cannot be used together")
	}

	req := &hubclient.UpdateMaintenanceRequest{}
	if forcedEnabled != nil {
		v := *forcedEnabled
		req.Enabled = &v
	} else {
		enabledChanged := flags.Changed("enabled")
		if !enabledChanged && !messageChanged && !clearMessage {
			return nil, newUsageError("specify at least one of --enabled, --message, or --clear-message")
		}
		if enabledChanged {
			v, err := flags.GetBool("enabled")
			if err != nil {
				return nil, err
			}
			req.Enabled = &v
		}
	}

	if messageChanged {
		msg, err := flags.GetString("message")
		if err != nil {
			return nil, err
		}
		req.Message = &msg
	} else if clearMessage {
		empty := ""
		req.Message = &empty
	}

	return req, nil
}

func runConfigHubMaintenanceGet(ctx context.Context, svc hubclient.AdminSettingsService, out, errw io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	state, err := svc.GetMaintenance(ctx)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	return writeMaintenanceState(out, format, state)
}

func runConfigHubMaintenanceUpdate(ctx context.Context, svc hubclient.AdminSettingsService, out, errw io.Writer, req *hubclient.UpdateMaintenanceRequest) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	state, err := svc.UpdateMaintenance(ctx, req)
	if err != nil {
		return reportSettingsError(out, errw, format, err, settingsScopeHint{})
	}
	return writeMaintenanceState(out, format, state)
}

func writeMaintenanceState(out io.Writer, format string, state *hubclient.MaintenanceState) error {
	if state == nil {
		return fmt.Errorf("hub returned an empty maintenance state")
	}
	if format != "" {
		return writeStructured(out, format, state)
	}
	status := "disabled"
	if state.Enabled {
		status = "enabled"
	}
	_, _ = fmt.Fprintf(out, "Maintenance mode: %s\n", status)
	if state.Message != "" {
		_, _ = fmt.Fprintf(out, "Message:          %s\n", state.Message)
	}
	return nil
}
