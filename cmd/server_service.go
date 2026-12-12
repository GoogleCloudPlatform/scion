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
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/service"
	"github.com/spf13/cobra"
)

// Test seams for deterministic unit tests without mutating host state.
var (
	serviceNewManager    = service.NewManager
	serviceCurrentGOOS   = func() string { return goruntime.GOOS }
	serviceExecutable    = resolveServerExecutable
	serviceUserHomeDir   = os.UserHomeDir
	serviceXDGConfigHome = func() string { return os.Getenv("XDG_CONFIG_HOME") }
)

func resolveServerExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("failed to find scion executable: %w", err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return "", fmt.Errorf("failed to resolve executable path: %w", err)
	}
	return executable, nil
}

// serverServiceRenderFlags holds shared flags used to render a systemd unit or
// launchd plist for `scion server service install|print` and `scion server install`.
type serverServiceRenderFlags struct {
	serviceType         string
	name                string
	envFile             string
	logFile             string
	workingDir          string
	hosted              bool
	configPath          string
	dbURL               string
	enableHub           bool
	enableRuntimeBroker bool
	enableWeb           bool
	host                string
	port                int
	webPort             int
	runtimeBrokerPort   int
}

func (f *serverServiceRenderFlags) bindRenderFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.serviceType, "type", "", "Service type: systemd or launchd (defaults to host platform)")
	cmd.Flags().StringVar(&f.name, "name", "", "Service unit name (systemd, default scion-server) or LaunchAgent label (launchd, default io.scion.server)")
	cmd.Flags().StringVar(&f.envFile, "env-file", "", "Path to environment file for EnvironmentFile= (systemd only; keeps secrets out of the unit file)")
	cmd.Flags().StringVar(&f.logFile, "log-file", "", "Path to stdout/stderr log file (launchd only; default ~/.scion/server.log)")
	cmd.Flags().StringVar(&f.workingDir, "working-dir", "", "Working directory for the service process (default: user home directory)")

	cmd.Flags().BoolVar(&f.hosted, "hosted", false, "Run server in hosted mode (--hosted)")
	cmd.Flags().StringVarP(&f.configPath, "config", "c", "", "Path to server configuration file passed via --config")
	cmd.Flags().StringVar(&f.dbURL, "db", "", "Database URL or path passed via --db")
	cmd.Flags().BoolVar(&f.enableHub, "enable-hub", false, "Pass --enable-hub to scion server start")
	cmd.Flags().BoolVar(&f.enableRuntimeBroker, "enable-runtime-broker", false, "Pass --enable-runtime-broker to scion server start")
	cmd.Flags().BoolVar(&f.enableWeb, "enable-web", false, "Pass --enable-web to scion server start")
	cmd.Flags().StringVar(&f.host, "host", "", "Listen address passed via --host")
	cmd.Flags().IntVar(&f.port, "port", 0, "Hub API port passed via --port")
	cmd.Flags().IntVar(&f.webPort, "web-port", 0, "Web frontend port passed via --web-port")
	cmd.Flags().IntVar(&f.runtimeBrokerPort, "runtime-broker-port", 0, "Runtime Broker API port passed via --runtime-broker-port")
}

func (f *serverServiceRenderFlags) buildSpec(cmd *cobra.Command, outputPath string, stderr io.Writer) (service.Spec, error) {
	format, err := service.ParseFormat(f.serviceType, serviceCurrentGOOS())
	if err != nil {
		if strings.TrimSpace(f.serviceType) != "" {
			return service.Spec{}, asUsageError(err)
		}
		return service.Spec{}, err
	}

	if f.envFile != "" && format != service.FormatSystemd {
		return service.Spec{}, newUsageError("--env-file is only supported for systemd services")
	}
	if f.logFile != "" && format != service.FormatLaunchd {
		return service.Spec{}, newUsageError("--log-file is only supported for launchd services; systemd captures output in journald")
	}
	if err := validateServicePort("--port", f.port, cmd != nil && cmd.Flags().Changed("port")); err != nil {
		return service.Spec{}, err
	}
	if err := validateServicePort("--web-port", f.webPort, cmd != nil && cmd.Flags().Changed("web-port")); err != nil {
		return service.Spec{}, err
	}
	if err := validateServicePort("--runtime-broker-port", f.runtimeBrokerPort, cmd != nil && cmd.Flags().Changed("runtime-broker-port")); err != nil {
		return service.Spec{}, err
	}

	workingDir, err := resolveServicePathIfRelative(f.workingDir)
	if err != nil {
		return service.Spec{}, asUsageError(fmt.Errorf("invalid --working-dir: %w", err))
	}
	envFile, err := resolveServicePathIfRelative(f.envFile)
	if err != nil {
		return service.Spec{}, asUsageError(fmt.Errorf("invalid --env-file: %w", err))
	}

	executable, err := serviceExecutable()
	if err != nil {
		return service.Spec{}, err
	}
	homeDir, err := serviceUserHomeDir()
	if err != nil {
		homeDir = ""
	}

	if dbURLHasCredentials(f.dbURL) && stderr != nil && !isJSONOutput() {
		_, _ = fmt.Fprintln(stderr, "Warning: --db appears to include embedded credentials; prefer setting SCION_SERVER_DATABASE_URL via --env-file or server config so secrets are not stored in service arguments.")
	}

	var extraArgs []string
	if f.configPath != "" {
		extraArgs = append(extraArgs, "--config", f.configPath)
	}
	if f.dbURL != "" {
		extraArgs = append(extraArgs, "--db", f.dbURL)
	}
	extraArgs = appendServiceBoolFlag(cmd, extraArgs, "enable-hub", f.enableHub)
	extraArgs = appendServiceBoolFlag(cmd, extraArgs, "enable-runtime-broker", f.enableRuntimeBroker)
	extraArgs = appendServiceBoolFlag(cmd, extraArgs, "enable-web", f.enableWeb)
	if f.host != "" {
		extraArgs = append(extraArgs, "--host", f.host)
	}
	if f.port > 0 {
		extraArgs = append(extraArgs, "--port", strconv.Itoa(f.port))
	}
	if f.webPort > 0 {
		extraArgs = append(extraArgs, "--web-port", strconv.Itoa(f.webPort))
	}
	if f.runtimeBrokerPort > 0 {
		extraArgs = append(extraArgs, "--runtime-broker-port", strconv.Itoa(f.runtimeBrokerPort))
	}

	spec := service.Spec{
		Format:       format,
		Executable:   executable,
		Args:         extraArgs,
		Hosted:       f.hosted,
		WorkingDir:   workingDir,
		EnvFile:      envFile,
		LogFile:      f.logFile,
		HomeDir:      homeDir,
		XDGConfigDir: serviceXDGConfigHome(),
		OutputPath:   outputPath,
	}
	if format == service.FormatSystemd {
		spec.UnitName = f.name
	} else {
		spec.Label = f.name
	}
	return spec, nil
}

// appendServiceBoolFlag forwards boolean server flags identically to
// appendDaemonBoolFlag so explicit --enable-hub=false overrides workstation
// defaults in the foreground child.
func appendServiceBoolFlag(cmd *cobra.Command, args []string, name string, val bool) []string {
	if cmd != nil && cmd.Flags().Changed(name) {
		return append(args, fmt.Sprintf("--%s=%t", name, val))
	}
	if val {
		return append(args, "--"+name)
	}
	return args
}

func resolveServicePathIfRelative(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	// Preserve explicit POSIX absolute paths as-is for cross-platform generation,
	// and preserve values with control chars or trailing backslashes so
	// Spec.Validate reports them accurately.
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) || strings.HasSuffix(p, `\`) || strings.ContainsAny(p, "\r\n\x00") {
		return p, nil
	}
	return filepath.Abs(p)
}

func validateServicePort(flagName string, val int, changed bool) error {
	if !changed && val == 0 {
		return nil
	}
	if val < 1 || val > 65535 {
		return newUsageError("%s must be between 1 and 65535, got %d", flagName, val)
	}
	return nil
}

func isDBPasswordKey(k string) bool {
	switch strings.ToLower(k) {
	case "password", "passwd":
		return true
	default:
		return false
	}
}

func dbURLHasCredentials(raw string) bool {
	if raw == "" {
		return false
	}
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass {
					return true
				}
			}
			for k, vals := range u.Query() {
				if isDBPasswordKey(k) && len(vals) > 0 && vals[0] != "" {
					return true
				}
			}
		} else {
			// Fallback when unencoded characters (e.g. '#', '%', '@') in the password
			// prevent url.Parse from succeeding: inspect the authority segment before '/' or '?'.
			afterScheme := raw[strings.Index(raw, "://")+3:]
			authority := afterScheme
			if idx := strings.IndexAny(authority, "/?"); idx >= 0 {
				authority = authority[:idx]
			}
			if atIdx := strings.LastIndex(authority, "@"); atIdx >= 0 {
				userInfo := authority[:atIdx]
				if colonIdx := strings.Index(userInfo, ":"); colonIdx >= 0 && colonIdx < len(userInfo)-1 {
					return true
				}
			}
		}
		// Also check raw query string in case url.Parse failed or escaped oddly.
		if qIdx := strings.Index(raw, "?"); qIdx >= 0 {
			for _, part := range strings.Split(raw[qIdx+1:], "&") {
				if k, v, ok := strings.Cut(part, "="); ok && v != "" && isDBPasswordKey(k) {
					return true
				}
			}
		}
	}

	// Libpq key=value DSN (e.g. "host=localhost user=scion ... dbname=scion").
	for _, field := range strings.Fields(raw) {
		if k, v, ok := strings.Cut(field, "="); ok && v != "" && isDBPasswordKey(k) {
			return true
		}
	}
	return false
}

func init() {
	serverCmd.AddCommand(newServerServiceCmd())
}

func newServerServiceCmd() *cobra.Command {
	svcCmd := &cobra.Command{
		Use:   "service",
		Short: "Install and manage a user-level background service for Scion server",
		Long: `Generate, install, inspect, and uninstall a user-level background service for
running 'scion server' without keeping an interactive terminal open.

Supported platforms:
- Linux:   systemd --user unit (~/.config/systemd/user/scion-server.service)
- macOS:   launchd LaunchAgent (~/Library/LaunchAgents/io.scion.server.plist)
- Windows: run 'scion server' inside WSL2 (native Windows CLI is client-only)

Service files are written with owner-only permissions (0600) and run the server
with --foreground so the service manager handles restarts and shutdown signals.

Examples:
  # Preview the generated service file without modifying disk
  scion server service print

  # Generate a macOS plist from Linux (or a systemd unit from macOS)
  scion server service print --type launchd

  # Install and immediately enable + start the user service
  scion server service install --enable --start

  # Check installation and runtime status (supports global --format json / --json)
  scion server service status

  # Stop, disable, and remove the service file
  scion server service uninstall`,
	}

	svcCmd.AddCommand(
		newServerServiceInstallCmd(),
		newServerServicePrintCmd(),
		newServerServiceUninstallCmd(),
		newServerServiceStatusCmd(),
	)
	return svcCmd
}

func newServerServiceInstallCmd() *cobra.Command {
	var (
		renderFlags serverServiceRenderFlags
		printOnly   bool
		dryRun      bool
		enable      bool
		start       bool
		noEnable    bool
		outputPath  string
	)

	cmd := &cobra.Command{
		Use:   "install",
		Args:  cobra.NoArgs,
		Short: "Install a user-level systemd or launchd service for Scion server",
		Long: `Write a user-level systemd unit (Linux) or launchd LaunchAgent plist (macOS)
with mode 0600 so the Scion server runs as a managed background service.

By default, only the service file is written and next-step activation commands
are printed. Pass --enable and/or --start to reload and activate the service
immediately, or pass --print / --dry-run to preview the rendered output without
writing any files or invoking systemctl/launchctl.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if noEnable && (enable || start) {
				return newUsageError("--no-enable cannot be combined with --enable or --start")
			}

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			spec, err := renderFlags.buildSpec(cmd, outputPath, errOut)
			if err != nil {
				return err
			}

			isDryRun := printOnly || dryRun
			if !isDryRun {
				if err := checkHostPlatformForWrite(spec.Format, outputPath, enable, start); err != nil {
					return err
				}
				if spec.Format == service.FormatSystemd && spec.HasCustomOutputPath() && (enable || start) {
					return newUsageError("cannot enable or start a systemd service written to custom --output path %q; systemd --user only loads units from the user unit directory", outputPath)
				}
			}

			mgr := serviceNewManager()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			res, err := mgr.Install(ctx, spec, service.InstallOptions{
				Enable: enable && !noEnable,
				Start:  start && !noEnable,
				DryRun: isDryRun,
			})
			if err != nil {
				return err
			}

			if isJSONOutput() {
				return writeJSONTo(out, res)
			}

			if res.DryRun {
				_, _ = fmt.Fprint(out, res.Content)
				return nil
			}

			action := "Installed"
			if res.Updated {
				action = "Updated"
			}
			_, _ = fmt.Fprintf(out, "%s %s service at %s (mode 0600)\n", action, res.Type, res.Path)
			if res.Enabled || res.Started {
				var states []string
				if res.Enabled {
					states = append(states, "enabled")
				}
				if res.Started {
					states = append(states, "started")
				}
				_, _ = fmt.Fprintf(out, "Service %s.\n", strings.Join(states, " and "))
			}
			if len(res.NextSteps) > 0 {
				_, _ = fmt.Fprintln(out)
				if res.Enabled || res.Started {
					_, _ = fmt.Fprintln(out, "Useful commands:")
				} else {
					_, _ = fmt.Fprintln(out, "Next steps:")
				}
				for _, step := range res.NextSteps {
					_, _ = fmt.Fprintf(out, "  %s\n", step)
				}
			}
			return nil
		},
	}

	renderFlags.bindRenderFlags(cmd)
	cmd.Flags().BoolVar(&printOnly, "print", false, "Print generated service file to stdout without writing to disk or calling systemctl/launchctl")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Alias for --print: preview generated service file without modifying disk or service state")
	cmd.Flags().BoolVar(&enable, "enable", false, "Enable the service to start at login via systemctl/launchctl")
	cmd.Flags().BoolVar(&start, "start", false, "Start (or restart) the service immediately via systemctl/launchctl")
	cmd.Flags().BoolVar(&noEnable, "no-enable", false, "Write the service file only and print activation instructions (do not call systemctl/launchctl)")
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Override destination path for the generated service file")
	return cmd
}

type servicePrintOutput struct {
	Type    service.Format `json:"type"`
	Path    string         `json:"path,omitempty"`
	Content string         `json:"content"`
}

func newServerServicePrintCmd() *cobra.Command {
	var renderFlags serverServiceRenderFlags

	cmd := &cobra.Command{
		Use:   "print",
		Args:  cobra.NoArgs,
		Short: "Print the generated systemd unit or launchd plist to stdout",
		Long: `Render and print the systemd unit or launchd LaunchAgent plist to stdout
without writing any files or invoking systemctl/launchctl.

On Linux and macOS, supports cross-platform generation with --type systemd or
--type launchd.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := renderFlags.buildSpec(cmd, "", cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			content, err := service.Render(spec)
			if err != nil {
				return err
			}
			if isJSONOutput() {
				unitPath, _ := service.UnitPath(spec)
				return writeJSONTo(cmd.OutOrStdout(), servicePrintOutput{
					Type:    spec.Format,
					Path:    unitPath,
					Content: content,
				})
			}
			_, _ = fmt.Fprint(cmd.OutOrStdout(), content)
			return nil
		},
	}

	renderFlags.bindRenderFlags(cmd)
	return cmd
}

func newServerServiceUninstallCmd() *cobra.Command {
	var (
		typeRaw    string
		outputPath string
		name       string
		noStop     bool
	)

	cmd := &cobra.Command{
		Use:   "uninstall",
		Args:  cobra.NoArgs,
		Short: "Stop, disable, and remove the Scion server user service",
		Long: `Disable and stop the user-level Scion server service (unless --no-stop is set)
and remove its service file. Succeeds cleanly if the service is already removed.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildTargetOnlySpec(typeRaw, name, outputPath)
			if err != nil {
				return err
			}
			mgr := serviceNewManager()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			res, err := mgr.Uninstall(ctx, spec, service.UninstallOptions{KeepRunning: noStop})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if isJSONOutput() {
				return writeJSONTo(out, res)
			}

			errOut := cmd.ErrOrStderr()
			for _, w := range res.Warnings {
				_, _ = fmt.Fprintf(errOut, "Warning: %s\n", w)
			}
			if res.AlreadyAbsent {
				_, _ = fmt.Fprintf(out, "Service is not installed (%s does not exist).\n", res.Path)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Removed %s service at %s\n", res.Type, res.Path)
			return nil
		},
	}

	cmd.Flags().StringVar(&typeRaw, "type", "", "Service type: systemd or launchd (defaults to host platform)")
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Override path of the service file to remove")
	cmd.Flags().StringVar(&name, "name", "", "Service unit name (systemd) or LaunchAgent label (launchd)")
	cmd.Flags().BoolVar(&noStop, "no-stop", false, "Remove the service file without calling systemctl/launchctl")
	return cmd
}

func newServerServiceStatusCmd() *cobra.Command {
	var (
		typeRaw    string
		outputPath string
		name       string
	)

	cmd := &cobra.Command{
		Use:   "status",
		Args:  cobra.NoArgs,
		Short: "Show installation and runtime status of the Scion server service",
		Long: `Check whether the user-level Scion server service file is installed and query
systemd --user or launchctl for its current enabled and active state.

Supports global --format json and --json for machine-readable output.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := buildTargetOnlySpec(typeRaw, name, outputPath)
			if err != nil {
				return err
			}
			mgr := serviceNewManager()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			st, err := mgr.Status(ctx, spec)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if isJSONOutput() {
				return writeJSONTo(out, st)
			}

			_, _ = fmt.Fprintf(out, "Type:      %s\n", st.Type)
			_, _ = fmt.Fprintf(out, "Service:   %s\n", st.Name)
			_, _ = fmt.Fprintf(out, "Path:      %s\n", st.Path)
			if st.Installed {
				_, _ = fmt.Fprintf(out, "Installed: yes (mode %s)\n", st.FileMode)
			} else {
				_, _ = fmt.Fprintln(out, "Installed: no")
			}
			if st.ManagerAvailable {
				_, _ = fmt.Fprintf(out, "Enabled:   %s\n", st.Enabled)
				_, _ = fmt.Fprintf(out, "Active:    %s\n", st.Active)
				if st.PID > 0 {
					_, _ = fmt.Fprintf(out, "PID:       %d\n", st.PID)
				}
			} else if st.Note != "" {
				_, _ = fmt.Fprintf(out, "Manager:   unavailable (%s)\n", st.Note)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&typeRaw, "type", "", "Service type: systemd or launchd (defaults to host platform)")
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Override path of the service file to inspect")
	cmd.Flags().StringVar(&name, "name", "", "Service unit name (systemd) or LaunchAgent label (launchd)")
	return cmd
}

func checkHostPlatformForWrite(targetFormat service.Format, outputPath string, enable, start bool) error {
	goos := serviceCurrentGOOS()
	nativeFmt, nativeErr := service.DefaultFormat(goos)
	if nativeErr != nil {
		if outputPath == "" || enable || start {
			return nativeErr
		}
		return nil
	}
	if targetFormat != nativeFmt {
		if enable || start {
			return newUsageError("cannot enable or start a %s service on %s", targetFormat, goos)
		}
		if outputPath == "" {
			return newUsageError("--type %s does not match host platform %s; pass --print or --output <path> to generate a service file for another platform", targetFormat, goos)
		}
	}
	return nil
}

func buildTargetOnlySpec(typeRaw, name, outputPath string) (service.Spec, error) {
	goos := serviceCurrentGOOS()
	format, err := service.ParseFormat(typeRaw, goos)
	if err != nil {
		if strings.TrimSpace(typeRaw) != "" {
			return service.Spec{}, asUsageError(err)
		}
		return service.Spec{}, err
	}
	homeDir, err := serviceUserHomeDir()
	if err != nil {
		homeDir = ""
	}
	spec := service.Spec{
		Format:       format,
		HomeDir:      homeDir,
		XDGConfigDir: serviceXDGConfigHome(),
		OutputPath:   outputPath,
	}
	if format == service.FormatSystemd {
		spec.UnitName = name
	} else {
		spec.Label = name
	}
	return spec, nil
}
