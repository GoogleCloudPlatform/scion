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

package service

import (
	"context"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedCall struct {
	name string
	args []string
}

type fakeRunner struct {
	calls     []recordedCall
	responder func(name string, args ...string) (CommandResult, error)
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (CommandResult, error) {
	cp := make([]string, len(args))
	copy(cp, args)
	f.calls = append(f.calls, recordedCall{name: name, args: cp})
	if f.responder != nil {
		return f.responder(name, args...)
	}
	return CommandResult{ExitCode: 0}, nil
}

func noOpSleep(_ context.Context, _ time.Duration) error { return nil }

func TestParseFormat(t *testing.T) {
	f, err := ParseFormat("", "linux")
	require.NoError(t, err)
	assert.Equal(t, FormatSystemd, f)

	f, err = ParseFormat("", "darwin")
	require.NoError(t, err)
	assert.Equal(t, FormatLaunchd, f)

	_, err = ParseFormat("", "windows")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "WSL2")
	assert.Contains(t, err.Error(), "--print --type systemd|launchd")

	f, err = ParseFormat("systemd", "darwin")
	require.NoError(t, err)
	assert.Equal(t, FormatSystemd, f)

	f, err = ParseFormat("launchd", "linux")
	require.NoError(t, err)
	assert.Equal(t, FormatLaunchd, f)

	_, err = ParseFormat("upstart", "linux")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid service type")
}

func TestRenderSystemd_WorkstationAndHosted(t *testing.T) {
	spec := Spec{
		Format:     FormatSystemd,
		Executable: "/usr/local/bin/scion",
		HomeDir:    "/home/operator",
	}
	out, err := Render(spec)
	require.NoError(t, err)

	assert.Contains(t, out, "[Unit]")
	assert.Contains(t, out, "Description=Scion Workstation Server")
	assert.Contains(t, out, "After=network.target")
	assert.Contains(t, out, "[Service]")
	assert.Contains(t, out, "Type=simple")
	assert.Contains(t, out, "WorkingDirectory=/home/operator")
	assert.Contains(t, out, "ExecStart=/usr/local/bin/scion server start --foreground")
	assert.Contains(t, out, "Restart=on-failure")
	assert.Contains(t, out, "RestartSec=5")
	assert.Contains(t, out, "KillSignal=SIGTERM")
	assert.Contains(t, out, "TimeoutStopSec=30")
	assert.Contains(t, out, "[Install]")
	assert.Contains(t, out, "WantedBy=default.target")
	assert.NotContains(t, out, "ExecStop=")
	assert.NotContains(t, out, "--hosted")

	hostedSpec := Spec{
		Format:     FormatSystemd,
		Executable: "/usr/local/bin/scion",
		Hosted:     true,
		Args:       []string{"--config", "/etc/scion/server.yaml", "--enable-hub", "--enable-web"},
		EnvFile:    "/home/operator/.config/scion/server.env",
		HomeDir:    "/home/operator",
	}
	hostedOut, err := Render(hostedSpec)
	require.NoError(t, err)

	assert.Contains(t, hostedOut, "Description=Scion Server (Hosted)")
	assert.Contains(t, hostedOut, "EnvironmentFile=/home/operator/.config/scion/server.env")
	assert.Contains(t, hostedOut, "ExecStart=/usr/local/bin/scion server start --foreground --hosted --config /etc/scion/server.yaml --enable-hub --enable-web")
}

func TestRenderSystemd_QuotingAndEscaping(t *testing.T) {
	spec := Spec{
		Format:     FormatSystemd,
		Executable: `/opt/My Scion/bin/scion`,
		Args: []string{
			"--config", `/home/user/my "quoted"\dir/$HOME/100%/server.yaml`,
			"--db", `/var/lib/scion/a b.db`,
		},
		WorkingDir: `/home/my user/100%work`,
		EnvFile:    `/home/my user/env%file`,
	}
	out, err := Render(spec)
	require.NoError(t, err)

	assert.Contains(t, out, `ExecStart="/opt/My Scion/bin/scion" server start --foreground --config "/home/user/my \"quoted\"\\dir/$$HOME/100%%/server.yaml" --db "/var/lib/scion/a b.db"`)
	// WorkingDirectory= and EnvironmentFile= must NOT be double-quoted (systemd.exec(5)).
	assert.Contains(t, out, "WorkingDirectory=/home/my user/100%%work\n")
	assert.Contains(t, out, "EnvironmentFile=/home/my user/env%%file\n")
}

func TestRenderSystemd_ValidationRejections(t *testing.T) {
	cases := []struct {
		name string
		spec Spec
	}{
		{
			name: "newline in executable",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion\nExecStartPre=/bin/evil"},
		},
		{
			name: "newline in arg",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", Args: []string{"--config", "a\nb"}},
		},
		{
			name: "null byte in env file",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", EnvFile: "/tmp/a\x00b"},
		},
		{
			name: "control char in home dir",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", HomeDir: "/home/u\nExecStart=/bin/evil"},
		},
		{
			name: "control char in xdg config dir",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", XDGConfigDir: "/xdg\rcfg"},
		},
		{
			name: "relative working dir",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", WorkingDir: "relative/dir"},
		},
		{
			name: "relative env file",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", EnvFile: "server.env"},
		},
		{
			name: "trailing backslash in description",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", Description: `Scion \`},
		},
		{
			name: "trailing backslash in working dir",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", WorkingDir: `/home/user\`},
		},
		{
			name: "trailing backslash in env file",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", EnvFile: `/etc/scion/env\`},
		},
		{
			name: "path traversal in unit name",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", UnitName: "../evil"},
		},
		{
			name: "leading dot in unit name",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", UnitName: ".hidden"},
		},
		{
			name: "empty after stripping .service",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", UnitName: ".service"},
		},
		{
			name: "bare @ unit name",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", UnitName: "@"},
		},
		{
			name: "multiple @ in unit name",
			spec: Spec{Format: FormatSystemd, Executable: "/usr/bin/scion", UnitName: "scion@@1"},
		},
		{
			name: "empty after stripping .plist",
			spec: Spec{Format: FormatLaunchd, Executable: "/usr/bin/scion", Label: ".plist"},
		},
		{
			name: "leading dot in launchd label",
			spec: Spec{Format: FormatLaunchd, Executable: "/usr/bin/scion", Label: ".io.scion"},
		},
		{
			name: "empty executable",
			spec: Spec{Format: FormatSystemd},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Render(tc.spec)
			require.Error(t, err)
		})
	}
}

func TestRenderLaunchd_ValidXMLAndEscaping(t *testing.T) {
	spec := Spec{
		Format:     FormatLaunchd,
		Executable: `/Applications/Scion & Co/scion`,
		Hosted:     true,
		Args:       []string{"--config", `/Users/alice/a<b&c>"d'e/server.yaml`},
		HomeDir:    `/Users/alice`,
		WorkingDir: `/Users/alice/work & play`,
		LogFile:    `/Users/alice/.scion/server & <log>.log`,
	}
	out, err := Render(spec)
	require.NoError(t, err)

	assert.Contains(t, out, "<string>io.scion.server</string>")
	assert.Contains(t, out, "<key>RunAtLoad</key>")
	assert.Contains(t, out, "<key>KeepAlive</key>")
	assert.Contains(t, out, "<key>SuccessfulExit</key>")
	assert.Contains(t, out, "<false/>")
	assert.Contains(t, out, "<key>ThrottleInterval</key>")
	assert.Contains(t, out, "<integer>5</integer>")
	assert.NotContains(t, out, "/tmp/scion-server.log")

	dec := xml.NewDecoder(strings.NewReader(out))
	var stringsSeen []string
	for {
		tok, decErr := dec.Token()
		if decErr != nil {
			if decErr.Error() == "EOF" {
				break
			}
			require.NoError(t, decErr, "launchd plist must be valid XML")
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "string" {
			var val string
			require.NoError(t, dec.DecodeElement(&val, &se))
			stringsSeen = append(stringsSeen, val)
		}
	}

	assert.Contains(t, stringsSeen, "io.scion.server")
	assert.Contains(t, stringsSeen, `/Applications/Scion & Co/scion`)
	assert.Contains(t, stringsSeen, `--hosted`)
	assert.Contains(t, stringsSeen, `/Users/alice/a<b&c>"d'e/server.yaml`)
	assert.Contains(t, stringsSeen, `/Users/alice/work & play`)
	assert.Contains(t, stringsSeen, `/Users/alice/.scion/server & <log>.log`)
}

func TestRenderLaunchd_DefaultLogPathInUserHome(t *testing.T) {
	spec := Spec{
		Format:     FormatLaunchd,
		Executable: "/usr/local/bin/scion",
		HomeDir:    "/Users/alice",
	}
	out, err := Render(spec)
	require.NoError(t, err)

	expectedLog := filepath.Join("/Users/alice", ".scion", "server.log")
	assert.Contains(t, out, "<string>"+expectedLog+"</string>")
	assert.NotContains(t, out, "/tmp/scion-server.log")
}

func TestUnitPath(t *testing.T) {
	p, err := UnitPath(Spec{Format: FormatSystemd, HomeDir: "/home/alice"})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/home/alice", ".config", "systemd", "user", "scion-server.service"), p)

	p, err = UnitPath(Spec{Format: FormatSystemd, HomeDir: "/home/alice", XDGConfigDir: "/xdg/cfg"})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/xdg/cfg", "systemd", "user", "scion-server.service"), p)

	p, err = UnitPath(Spec{Format: FormatLaunchd, HomeDir: "/Users/alice"})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/Users/alice", "Library", "LaunchAgents", "io.scion.server.plist"), p)

	p, err = UnitPath(Spec{Format: FormatSystemd, HomeDir: "/home/alice", OutputPath: "/custom/path/unit.service"})
	require.NoError(t, err)
	assert.Equal(t, "/custom/path/unit.service", p)
}

func TestManagerInstallUninstall_IdempotentAndPerms0600(t *testing.T) {
	tmpHome := t.TempDir()
	runner := &fakeRunner{}
	mgr := &Manager{
		Runner: runner,
		UID:    func() int { return 501 },
		Sleep:  noOpSleep,
	}

	spec := Spec{
		Format:     FormatSystemd,
		Executable: "/usr/local/bin/scion",
		HomeDir:    tmpHome,
	}

	// Dry-run does not touch disk or invoke systemctl.
	dryRes, err := mgr.Install(context.Background(), spec, InstallOptions{DryRun: true})
	require.NoError(t, err)
	assert.True(t, dryRes.DryRun)
	assert.Contains(t, dryRes.Content, "[Unit]")
	assert.Empty(t, runner.calls)
	_, statErr := os.Stat(dryRes.Path)
	assert.True(t, os.IsNotExist(statErr), "dry-run must not write file")

	// First install writes file with 0600 permissions and does not call systemctl without --enable/--start.
	res1, err := mgr.Install(context.Background(), spec, InstallOptions{})
	require.NoError(t, err)
	assert.True(t, res1.Created)
	assert.False(t, res1.Updated)
	assert.Empty(t, runner.calls)
	assert.NotEmpty(t, res1.NextSteps)

	info, err := os.Stat(res1.Path)
	require.NoError(t, err)
	if goruntime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Loosen permissions to 0644, then re-install with Enable+Start -> resets to 0600 and runs daemon-reload, enable, restart.
	if goruntime.GOOS != "windows" {
		require.NoError(t, os.Chmod(res1.Path, 0o644))
	}
	res2, err := mgr.Install(context.Background(), spec, InstallOptions{Enable: true, Start: true})
	require.NoError(t, err)
	assert.False(t, res2.Created)
	assert.True(t, res2.Updated)
	assert.True(t, res2.Enabled)
	assert.True(t, res2.Started)

	info2, err := os.Stat(res2.Path)
	require.NoError(t, err)
	if goruntime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info2.Mode().Perm())
	}
	require.Len(t, runner.calls, 3)
	assert.Equal(t, []string{"--user", "daemon-reload"}, runner.calls[0].args)
	assert.Equal(t, []string{"--user", "enable", "scion-server.service"}, runner.calls[1].args)
	assert.Equal(t, []string{"--user", "restart", "scion-server.service"}, runner.calls[2].args)

	// Uninstall stops/disables, removes file, and reloads daemon.
	runner.calls = nil
	un1, err := mgr.Uninstall(context.Background(), spec, UninstallOptions{})
	require.NoError(t, err)
	assert.True(t, un1.Removed)
	assert.False(t, un1.AlreadyAbsent)
	_, statErr = os.Stat(res1.Path)
	assert.True(t, os.IsNotExist(statErr))
	require.Len(t, runner.calls, 2)
	assert.Equal(t, []string{"--user", "disable", "--now", "scion-server.service"}, runner.calls[0].args)
	assert.Equal(t, []string{"--user", "daemon-reload"}, runner.calls[1].args)

	// Second uninstall is idempotent.
	runner.calls = nil
	un2, err := mgr.Uninstall(context.Background(), spec, UninstallOptions{})
	require.NoError(t, err)
	assert.False(t, un2.Removed)
	assert.True(t, un2.AlreadyAbsent)
	assert.Empty(t, runner.calls)
}

func TestManagerCustomOutput_SystemdIsolationAndShellQuoting(t *testing.T) {
	tmpHome := t.TempDir()
	customPath := filepath.Join(tmpHome, "my custom dir", "scion-custom.service")
	runner := &fakeRunner{}
	mgr := &Manager{Runner: runner, Sleep: noOpSleep}

	spec := Spec{
		Format:     FormatSystemd,
		Executable: "/usr/local/bin/scion",
		HomeDir:    tmpHome,
		OutputPath: customPath,
	}

	// Refuses --enable / --start when writing to a custom --output path on systemd.
	_, err := mgr.Install(context.Background(), spec, InstallOptions{Enable: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "custom --output")
	assert.Empty(t, runner.calls)

	// Writing without --enable/--start succeeds and shell-quotes NextSteps.
	res, err := mgr.Install(context.Background(), spec, InstallOptions{})
	require.NoError(t, err)
	assert.True(t, res.Created)
	require.NotEmpty(t, res.NextSteps)
	assert.Contains(t, res.NextSteps[0], "'"+customPath+"'")

	// Status does NOT query systemctl for the default unit.
	st, err := mgr.Status(context.Background(), spec)
	require.NoError(t, err)
	assert.True(t, st.Installed)
	assert.False(t, st.ManagerAvailable)
	assert.Contains(t, st.Note, "custom --output")
	assert.Empty(t, runner.calls)

	// Uninstall removes the custom file without calling systemctl on the default unit.
	un, err := mgr.Uninstall(context.Background(), spec, UninstallOptions{})
	require.NoError(t, err)
	assert.True(t, un.Removed)
	assert.Empty(t, runner.calls)
}

func TestManagerRefusesSymlinkTargets(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	tmpHome := t.TempDir()
	spec := Spec{
		Format:     FormatSystemd,
		Executable: "/usr/local/bin/scion",
		HomeDir:    tmpHome,
	}
	target, err := UnitPath(spec)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))

	decoy := filepath.Join(tmpHome, "decoy.txt")
	require.NoError(t, os.WriteFile(decoy, []byte("keep"), 0o600))
	require.NoError(t, os.Symlink(decoy, target))

	mgr := &Manager{Runner: &fakeRunner{}, Sleep: noOpSleep}

	_, err = mgr.Install(context.Background(), spec, InstallOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")

	_, err = mgr.Status(context.Background(), spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")

	_, err = mgr.Uninstall(context.Background(), spec, UninstallOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")
}

func TestManagerInstallUninstall_LaunchdLifecycleAndRetry(t *testing.T) {
	tmpHome := t.TempDir()
	bootstrapAttempts := 0
	runner := &fakeRunner{
		responder: func(name string, args ...string) (CommandResult, error) {
			if name == "launchctl" && len(args) > 0 && args[0] == "bootstrap" {
				bootstrapAttempts++
				if bootstrapAttempts == 1 {
					return CommandResult{Stderr: "Bootstrap failed: 5: Input/output error", ExitCode: 5}, errors.New("exit status 5")
				}
			}
			if name == "launchctl" && len(args) > 0 && args[0] == "bootout" {
				return CommandResult{Stderr: "Boot-out failed: 3: No such process", ExitCode: 3}, errors.New("exit status 3")
			}
			return CommandResult{}, nil
		},
	}
	mgr := &Manager{
		Runner: runner,
		UID:    func() int { return 501 },
		Sleep:  noOpSleep,
	}
	spec := Spec{
		Format:     FormatLaunchd,
		Executable: "/usr/local/bin/scion",
		HomeDir:    tmpHome,
	}

	res, err := mgr.Install(context.Background(), spec, InstallOptions{Enable: true, Start: true})
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.True(t, res.Enabled)
	assert.True(t, res.Started)
	assert.Equal(t, 2, bootstrapAttempts, "should retry transient bootstrap failure after bootout")

	// Verify order: enable BEFORE bootout + bootstrap!
	require.Len(t, runner.calls, 4)
	assert.Equal(t, "launchctl", runner.calls[0].name)
	assert.Equal(t, []string{"enable", "gui/501/io.scion.server"}, runner.calls[0].args)
	assert.Equal(t, []string{"bootout", "gui/501/io.scion.server"}, runner.calls[1].args)
	assert.Equal(t, []string{"bootstrap", "gui/501", res.Path}, runner.calls[2].args)
	assert.Equal(t, []string{"bootstrap", "gui/501", res.Path}, runner.calls[3].args)

	// Uninstall silently ignores exit 3 ("No such process" / not loaded) without warnings.
	runner.calls = nil
	un, err := mgr.Uninstall(context.Background(), spec, UninstallOptions{})
	require.NoError(t, err)
	assert.True(t, un.Removed)
	assert.Empty(t, un.Warnings)
	require.Len(t, runner.calls, 1)
	assert.Equal(t, []string{"bootout", "gui/501/io.scion.server"}, runner.calls[0].args)
}

func TestManagerStatus_SystemdAndLaunchd(t *testing.T) {
	t.Run("systemd installed and active", func(t *testing.T) {
		tmpHome := t.TempDir()
		spec := Spec{Format: FormatSystemd, Executable: "/usr/local/bin/scion", HomeDir: tmpHome}
		runner := &fakeRunner{
			responder: func(name string, args ...string) (CommandResult, error) {
				if len(args) >= 2 && args[1] == "is-enabled" {
					return CommandResult{Stdout: "enabled\n", ExitCode: 0}, nil
				}
				if len(args) >= 2 && args[1] == "is-active" {
					return CommandResult{Stdout: "active\n", ExitCode: 0}, nil
				}
				return CommandResult{}, nil
			},
		}
		mgr := &Manager{Runner: runner, Sleep: noOpSleep}
		_, err := mgr.Install(context.Background(), spec, InstallOptions{})
		require.NoError(t, err)

		st, err := mgr.Status(context.Background(), spec)
		require.NoError(t, err)
		assert.True(t, st.Installed)
		assert.True(t, st.ManagerAvailable)
		assert.Equal(t, "enabled", st.Enabled)
		assert.Equal(t, "active", st.Active)
		if goruntime.GOOS != "windows" {
			assert.Equal(t, "0600", st.FileMode)
		}
	})

	t.Run("systemd not installed and manager missing", func(t *testing.T) {
		tmpHome := t.TempDir()
		spec := Spec{Format: FormatSystemd, Executable: "/usr/local/bin/scion", HomeDir: tmpHome}
		runner := &fakeRunner{
			responder: func(name string, args ...string) (CommandResult, error) {
				return CommandResult{ExitCode: -1}, errors.New("exec: \"systemctl\": executable file not found in $PATH")
			},
		}
		mgr := &Manager{Runner: runner, Sleep: noOpSleep}
		st, err := mgr.Status(context.Background(), spec)
		require.NoError(t, err)
		assert.False(t, st.Installed)
		assert.False(t, st.ManagerAvailable)
		assert.Equal(t, "unknown", st.Active)
	})

	t.Run("launchd running ignores nested blocks", func(t *testing.T) {
		tmpHome := t.TempDir()
		spec := Spec{Format: FormatLaunchd, Executable: "/usr/local/bin/scion", HomeDir: tmpHome}
		runner := &fakeRunner{
			responder: func(name string, args ...string) (CommandResult, error) {
				return CommandResult{
					Stdout: "gui/501/io.scion.server = {\n" +
						"\tnested = {\n" +
						"\t\tstate = not running\n" +
						"\t\tpid = 9999\n" +
						"\t}\n" +
						"\tstate = running\n" +
						"\tpid = 4242\n" +
						"}\n",
					ExitCode: 0,
				}, nil
			},
		}
		mgr := &Manager{Runner: runner, UID: func() int { return 501 }, Sleep: noOpSleep}
		_, err := mgr.Install(context.Background(), spec, InstallOptions{})
		require.NoError(t, err)

		st, err := mgr.Status(context.Background(), spec)
		require.NoError(t, err)
		assert.True(t, st.Installed)
		assert.True(t, st.ManagerAvailable)
		assert.Equal(t, "active", st.Active)
		assert.Equal(t, "enabled", st.Enabled)
		assert.Equal(t, 4242, st.PID)
	})

	t.Run("launchd state not running normalized to inactive", func(t *testing.T) {
		state, pid := parseLaunchctlPrint("gui/501/io.scion.server = {\n\tstate = not running\n}\n")
		assert.Equal(t, "inactive", state)
		assert.Equal(t, 0, pid)
	})

	t.Run("launchd not loaded distinguishes from unavailable domain", func(t *testing.T) {
		tmpHome := t.TempDir()
		spec := Spec{Format: FormatLaunchd, Executable: "/usr/local/bin/scion", HomeDir: tmpHome}
		notLoadedRunner := &fakeRunner{
			responder: func(name string, args ...string) (CommandResult, error) {
				return CommandResult{Stderr: "Could not find service \"io.scion.server\" in domain for user gui: 501", ExitCode: 113}, errors.New("exit status 113")
			},
		}
		mgr := &Manager{Runner: notLoadedRunner, UID: func() int { return 501 }, Sleep: noOpSleep}
		_, err := mgr.Install(context.Background(), spec, InstallOptions{})
		require.NoError(t, err)

		st, err := mgr.Status(context.Background(), spec)
		require.NoError(t, err)
		assert.True(t, st.Installed)
		assert.True(t, st.ManagerAvailable)
		assert.Equal(t, "not-loaded", st.Enabled)
		assert.Equal(t, "inactive", st.Active)

		noDomainRunner := &fakeRunner{
			responder: func(name string, args ...string) (CommandResult, error) {
				return CommandResult{Stderr: "Bad request. Domain does not support specified action", ExitCode: 125}, errors.New("exit status 125")
			},
		}
		mgr2 := &Manager{Runner: noDomainRunner, UID: func() int { return 501 }, Sleep: noOpSleep}
		st2, err := mgr2.Status(context.Background(), spec)
		require.NoError(t, err)
		assert.True(t, st2.Installed)
		assert.False(t, st2.ManagerAvailable)
		assert.Equal(t, "unknown", st2.Active)
		assert.Contains(t, st2.Note, "launchctl unavailable")
	})
}
