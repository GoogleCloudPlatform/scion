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

var (
	configHubMaintenanceSetEnabled      bool
	configHubMaintenanceSetMessage      string
	configHubMaintenanceSetClearMessage bool

	configHubMaintenanceOnMessage      string
	configHubMaintenanceOnClearMessage bool

	configHubMaintenanceOffMessage      string
	configHubMaintenanceOffClearMessage bool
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
		enabledChanged := cmd.Flags().Changed("enabled")
		messageChanged := cmd.Flags().Changed("message")
		clearChanged := configHubMaintenanceSetClearMessage

		if messageChanged && clearChanged {
			return newUsageError("--message and --clear-message cannot be used together")
		}
		if !enabledChanged && !messageChanged && !clearChanged {
			return newUsageError("specify at least one of --enabled, --message, or --clear-message")
		}

		req := &hubclient.UpdateMaintenanceRequest{}
		if enabledChanged {
			v := configHubMaintenanceSetEnabled
			req.Enabled = &v
		}
		if messageChanged {
			msg := configHubMaintenanceSetMessage
			req.Message = &msg
		} else if clearChanged {
			empty := ""
			req.Message = &empty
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
		messageChanged := cmd.Flags().Changed("message")
		if messageChanged && configHubMaintenanceOnClearMessage {
			return newUsageError("--message and --clear-message cannot be used together")
		}

		enabled := true
		req := &hubclient.UpdateMaintenanceRequest{Enabled: &enabled}
		if messageChanged {
			msg := configHubMaintenanceOnMessage
			req.Message = &msg
		} else if configHubMaintenanceOnClearMessage {
			empty := ""
			req.Message = &empty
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
		messageChanged := cmd.Flags().Changed("message")
		if messageChanged && configHubMaintenanceOffClearMessage {
			return newUsageError("--message and --clear-message cannot be used together")
		}

		enabled := false
		req := &hubclient.UpdateMaintenanceRequest{Enabled: &enabled}
		if messageChanged {
			msg := configHubMaintenanceOffMessage
			req.Message = &msg
		} else if configHubMaintenanceOffClearMessage {
			empty := ""
			req.Message = &empty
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

	configHubMaintenanceSetCmd.Flags().BoolVar(&configHubMaintenanceSetEnabled, "enabled", false, "Enable or disable maintenance mode")
	configHubMaintenanceSetCmd.Flags().StringVar(&configHubMaintenanceSetMessage, "message", "", "Maintenance banner message")
	configHubMaintenanceSetCmd.Flags().BoolVar(&configHubMaintenanceSetClearMessage, "clear-message", false, "Clear the custom maintenance banner message")

	configHubMaintenanceOnCmd.Flags().StringVar(&configHubMaintenanceOnMessage, "message", "", "Maintenance banner message")
	configHubMaintenanceOnCmd.Flags().BoolVar(&configHubMaintenanceOnClearMessage, "clear-message", false, "Clear the custom maintenance banner message")

	configHubMaintenanceOffCmd.Flags().StringVar(&configHubMaintenanceOffMessage, "message", "", "Maintenance banner message")
	configHubMaintenanceOffCmd.Flags().BoolVar(&configHubMaintenanceOffClearMessage, "clear-message", false, "Clear the custom maintenance banner message")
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
