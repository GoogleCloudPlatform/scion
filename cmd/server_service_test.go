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
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cmdFakeRunner struct {
	calls     [][]string
	responder func(name string, args ...string) (service.CommandResult, error)
}

func (f *cmdFakeRunner) Run(_ context.Context, name string, args ...string) (service.CommandResult, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	if f.responder != nil {
		return f.responder(name, args...)
	}
	return service.CommandResult{ExitCode: 0}, nil
}

func stubServiceEnv(t *testing.T, goos, homeDir string, runner service.Runner) {
	t.Helper()
	origMgr := serviceNewManager
	origGOOS := serviceCurrentGOOS
	origExec := serviceExecutable
	origHome := serviceUserHomeDir
	origXDG := serviceXDGConfigHome
	origFmt := outputFormat
	origJSON := outputJSONFlag

	outputFormat = ""
	outputJSONFlag = false
	serviceNewManager = func() *service.Manager {
		return &service.Manager{
			Runner: runner,
			UID:    func() int { return 501 },
			Sleep:  func(_ context.Context, _ time.Duration) error { return nil },
		}
	}
	serviceCurrentGOOS = func() string { return goos }
	serviceExecutable = func() (string, error) { return "/usr/local/bin/scion", nil }
	serviceUserHomeDir = func() (string, error) { return homeDir, nil }
	serviceXDGConfigHome = func() string { return "" }

	t.Cleanup(func() {
		serviceNewManager = origMgr
		serviceCurrentGOOS = origGOOS
		serviceExecutable = origExec
		serviceUserHomeDir = origHome
		serviceXDGConfigHome = origXDG
		outputFormat = origFmt
		outputJSONFlag = origJSON
	})
}

func execServerServiceCmd(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newServerServiceCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestServerService_CommandModeGuards(t *testing.T) {
	for _, p := range []string{
		"server.service",
		"server.service.install",
		"server.service.uninstall",
		"server.service.status",
		"server.service.print",
	} {
		assert.False(t, agentAllowed[p], "agentAllowed must not list %s", p)
		assert.False(t, windowsAllowed[p], "windowsAllowed must not list %s", p)
	}
}

func TestServerService_NoArgsRejected(t *testing.T) {
	tmpHome := t.TempDir()
	runner := &cmdFakeRunner{}
	stubServiceEnv(t, "linux", tmpHome, runner)

	for _, sub := range []string{"install", "print", "uninstall", "status"} {
		t.Run("service_"+sub, func(t *testing.T) {
			_, _, err := execServerServiceCmd(t, sub, "unexpected-arg")
			require.Error(t, err)
			assert.Empty(t, runner.calls)
		})
	}

	// Verify serverInstallCmd also rejects positional arguments.
	assert.Error(t, serverInstallCmd.Args(serverInstallCmd, []string{"unexpected-arg"}))
}

func TestServerService_PrintCrossPlatform(t *testing.T) {
	tmpHome := t.TempDir()
	runner := &cmdFakeRunner{}
	stubServiceEnv(t, "linux", tmpHome, runner)

	// On Linux, --type launchd prints a valid launchd plist without touching disk.
	stdout, _, err := execServerServiceCmd(t, "print", "--type", "launchd", "--hosted", "--config", "/etc/scion/server.yaml", "--enable-hub")
	require.NoError(t, err)
	assert.Contains(t, stdout, "<string>io.scion.server</string>")
	assert.Contains(t, stdout, "<string>--hosted</string>")
	assert.Contains(t, stdout, "<string>--config</string>")
	assert.Contains(t, stdout, "<string>/etc/scion/server.yaml</string>")
	assert.Contains(t, stdout, "<string>--enable-hub=true</string>")
	assert.Empty(t, runner.calls)

	// On macOS, --dry-run --type systemd prints a valid systemd unit without touching disk.
	stubServiceEnv(t, "darwin", tmpHome, runner)
	stdout, _, err = execServerServiceCmd(t, "install", "--dry-run", "--type", "systemd", "--db", "/var/lib/scion/hub.db", "--env-file", "/etc/scion/server.env")
	require.NoError(t, err)
	assert.Contains(t, stdout, "ExecStart=/usr/local/bin/scion server start --foreground --db /var/lib/scion/hub.db")
	assert.Contains(t, stdout, "EnvironmentFile=/etc/scion/server.env")
	assert.Empty(t, runner.calls)

	// Explicit false booleans are forwarded (--enable-web=false overrides workstation default).
	stdout, _, err = execServerServiceCmd(t, "print", "--type", "systemd", "--enable-web=false", "--enable-runtime-broker=false")
	require.NoError(t, err)
	assert.Contains(t, stdout, "--enable-runtime-broker=false --enable-web=false")

	// Relative --env-file and --working-dir are resolved to absolute paths for systemd.
	stdout, _, err = execServerServiceCmd(t, "print", "--type", "systemd", "--env-file", "server.env", "--working-dir", ".")
	require.NoError(t, err)
	absEnv, err := filepath.Abs("server.env")
	require.NoError(t, err)
	absWD, err := filepath.Abs(".")
	require.NoError(t, err)
	assert.Contains(t, stdout, "EnvironmentFile="+absEnv+"\n")
	assert.Contains(t, stdout, "WorkingDirectory="+absWD+"\n")
}

func TestServerService_InstallStatusUninstall_LinuxAndGlobalJSON(t *testing.T) {
	tmpHome := t.TempDir()
	runner := &cmdFakeRunner{
		responder: func(name string, args ...string) (service.CommandResult, error) {
			if len(args) >= 2 && args[1] == "is-enabled" {
				return service.CommandResult{Stdout: "enabled\n"}, nil
			}
			if len(args) >= 2 && args[1] == "is-active" {
				return service.CommandResult{Stdout: "active\n"}, nil
			}
			return service.CommandResult{}, nil
		},
	}
	stubServiceEnv(t, "linux", tmpHome, runner)

	// Install without --enable/--start writes file with 0600 perms and prints next steps.
	stdout, _, err := execServerServiceCmd(t, "install", "--enable-hub", "--enable-runtime-broker", "--enable-web")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Installed systemd service")
	assert.Contains(t, stdout, "systemctl --user daemon-reload")
	assert.Empty(t, runner.calls)

	unitPath := filepath.Join(tmpHome, ".config", "systemd", "user", "scion-server.service")
	data, err := os.ReadFile(unitPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), "--enable-hub=true --enable-runtime-broker=true --enable-web=true")
	if goruntime.GOOS != "windows" {
		info, statErr := os.Stat(unitPath)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Global --format json works cleanly on status, print, install, and uninstall (not shadowed!).
	outputFormat = "json"
	stdout, _, err = execServerServiceCmd(t, "status")
	require.NoError(t, err)
	var st service.ServiceStatus
	require.NoError(t, json.Unmarshal([]byte(stdout), &st))
	assert.True(t, st.Installed)
	assert.Equal(t, service.FormatSystemd, st.Type)
	assert.Equal(t, "enabled", st.Enabled)
	assert.Equal(t, "active", st.Active)

	stdout, _, err = execServerServiceCmd(t, "print")
	require.NoError(t, err)
	var pr servicePrintOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &pr))
	assert.Equal(t, service.FormatSystemd, pr.Type)
	assert.Contains(t, pr.Content, "[Unit]")

	// Re-install with --enable --start in JSON mode calls daemon-reload, enable, restart.
	runner.calls = nil
	stdout, _, err = execServerServiceCmd(t, "install", "--enable", "--start")
	require.NoError(t, err)
	var instRes service.InstallResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &instRes))
	assert.True(t, instRes.Updated)
	assert.True(t, instRes.Enabled)
	assert.True(t, instRes.Started)
	require.Len(t, runner.calls, 3)
	assert.Equal(t, []string{"systemctl", "--user", "daemon-reload"}, runner.calls[0])
	assert.Equal(t, []string{"systemctl", "--user", "enable", "scion-server.service"}, runner.calls[1])
	assert.Equal(t, []string{"systemctl", "--user", "restart", "scion-server.service"}, runner.calls[2])

	// Uninstall in JSON mode removes file; second uninstall is idempotent.
	runner.calls = nil
	stdout, _, err = execServerServiceCmd(t, "uninstall")
	require.NoError(t, err)
	var unRes service.UninstallResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &unRes))
	assert.True(t, unRes.Removed)
	_, statErr := os.Stat(unitPath)
	assert.True(t, os.IsNotExist(statErr))

	outputFormat = ""
	stdout, _, err = execServerServiceCmd(t, "uninstall")
	require.NoError(t, err)
	assert.Contains(t, stdout, "not installed")
}

func TestServerService_FlagValidation(t *testing.T) {
	tmpHome := t.TempDir()
	stubServiceEnv(t, "linux", tmpHome, &cmdFakeRunner{})

	cases := []struct {
		name      string
		args      []string
		wantErr   string
		wantUsage bool
	}{
		{
			name:      "no-enable combined with enable",
			args:      []string{"install", "--no-enable", "--enable"},
			wantErr:   "--no-enable cannot be combined",
			wantUsage: true,
		},
		{
			name:      "no-enable combined with start",
			args:      []string{"install", "--no-enable", "--start"},
			wantErr:   "--no-enable cannot be combined",
			wantUsage: true,
		},
		{
			name:      "invalid service type",
			args:      []string{"print", "--type", "sysv"},
			wantErr:   "invalid service type",
			wantUsage: true,
		},
		{
			name:      "env-file with launchd",
			args:      []string{"print", "--type", "launchd", "--env-file", "/tmp/env"},
			wantErr:   "--env-file is only supported for systemd",
			wantUsage: true,
		},
		{
			name:      "log-file with systemd",
			args:      []string{"print", "--type", "systemd", "--log-file", "/tmp/server.log"},
			wantErr:   "--log-file is only supported for launchd",
			wantUsage: true,
		},
		{
			name:      "cross-platform install without print or output",
			args:      []string{"install", "--type", "launchd"},
			wantErr:   "does not match host platform",
			wantUsage: true,
		},
		{
			name:      "cross-platform enable rejected even with output",
			args:      []string{"install", "--type", "launchd", "--output", filepath.Join(tmpHome, "out.plist"), "--enable"},
			wantErr:   "cannot enable or start",
			wantUsage: true,
		},
		{
			name:      "custom output with enable rejected on systemd",
			args:      []string{"install", "--output", filepath.Join(tmpHome, "custom.service"), "--enable"},
			wantErr:   "custom --output",
			wantUsage: true,
		},
		{
			name:      "invalid port",
			args:      []string{"print", "--port", "70000"},
			wantErr:   "--port must be between",
			wantUsage: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := execServerServiceCmd(t, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			if tc.wantUsage {
				assert.True(t, isUsageError(err), "expected usageError for %q, got %T", tc.name, err)
			}
		})
	}
}

func TestServerService_DBCredentialDetection(t *testing.T) {
	assert.True(t, dbURLHasCredentials("postgres://user:secret@localhost:5432/scion"))
	assert.True(t, dbURLHasCredentials("postgresql://user:p#ss%word@localhost:5432/scion"))
	assert.True(t, dbURLHasCredentials("postgres://user@localhost:5432/scion?sslmode=require&password=secret"))
	assert.True(t, dbURLHasCredentials("host=localhost port=5432 user=scion password=secret dbname=scion"))
	assert.False(t, dbURLHasCredentials("sqlite:///var/lib/scion/hub.db"))
	assert.False(t, dbURLHasCredentials("postgres://user@localhost:5432/scion?sslmode=require"))
	assert.False(t, dbURLHasCredentials("/var/lib/scion/hub.db"))

	tmpHome := t.TempDir()
	stubServiceEnv(t, "linux", tmpHome, &cmdFakeRunner{})

	_, stderr, err := execServerServiceCmd(t, "print", "--db", "host=localhost user=scion password=secret dbname=scion")
	require.NoError(t, err)
	assert.Contains(t, stderr, "SCION_SERVER_DATABASE_URL")
}

func TestServerService_InstallStatusUninstall_Darwin(t *testing.T) {
	tmpHome := t.TempDir()
	runner := &cmdFakeRunner{
		responder: func(name string, args ...string) (service.CommandResult, error) {
			if name == "launchctl" && len(args) >= 1 && args[0] == "print" {
				return service.CommandResult{
					Stdout: "gui/501/io.scion.server = {\n\tstate = running\n\tpid = 7331\n}\n",
				}, nil
			}
			return service.CommandResult{}, nil
		},
	}
	stubServiceEnv(t, "darwin", tmpHome, runner)

	// --print flag does not touch disk or invoke launchctl.
	stdout, _, err := execServerServiceCmd(t, "install", "--print", "--log-file", filepath.Join(tmpHome, "custom.log"))
	require.NoError(t, err)
	assert.Contains(t, stdout, "<string>io.scion.server</string>")
	assert.Contains(t, stdout, "<string>"+filepath.Join(tmpHome, "custom.log")+"</string>")
	assert.Empty(t, runner.calls)

	plistPath := filepath.Join(tmpHome, "Library", "LaunchAgents", "io.scion.server.plist")
	_, statErr := os.Stat(plistPath)
	assert.True(t, os.IsNotExist(statErr))

	// Install + --enable + --start writes 0600 plist and invokes launchctl.
	stdout, _, err = execServerServiceCmd(t, "install", "--enable", "--start")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Installed launchd service")
	assert.Contains(t, stdout, "Service enabled and started.")
	if goruntime.GOOS != "windows" {
		info, err := os.Stat(plistPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Human-readable status shows PID and active state.
	stdout, _, err = execServerServiceCmd(t, "status")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Type:      launchd")
	assert.Contains(t, stdout, "Installed: yes")
	assert.Contains(t, stdout, "Active:    active")
	assert.Contains(t, stdout, "PID:       7331")

	// Uninstall with --no-stop removes file without invoking launchctl.
	runner.calls = nil
	stdout, _, err = execServerServiceCmd(t, "uninstall", "--no-stop")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Removed launchd service")
	assert.Empty(t, runner.calls)
}
