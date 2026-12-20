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
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonRunnableGroups walks root recursively (including hidden groups, excluding
// Cobra's built-in "help" command) and returns the token path of every command
// group that has subcommands and no Run/RunE.
func nonRunnableGroups(root *cobra.Command) [][]string {
	var groups [][]string
	var walk func(parent *cobra.Command, prefix []string)
	walk = func(parent *cobra.Command, prefix []string) {
		for _, child := range parent.Commands() {
			if child.Name() == "help" {
				continue
			}
			path := append(append([]string(nil), prefix...), child.Name())
			if child.HasSubCommands() {
				if !child.Runnable() {
					groups = append(groups, path)
				}
				walk(child, path)
			}
		}
	}
	walk(root, nil)
	return groups
}

// TestGroupUnknownSubcommand_Census walks the entire command tree and verifies
// that every command group without Run/RunE rejects an unknown positional
// subcommand with a non-zero exit code and the standard error on stderr.
func TestGroupUnknownSubcommand_Census(t *testing.T) {
	groups := nonRunnableGroups(rootCmd)
	// Guard against the walk silently finding nothing or only a handful of groups.
	require.GreaterOrEqual(t, len(groups), 20, "expected at least 20 non-runnable command groups in rootCmd, found %d", len(groups))
	t.Logf("census non-runnable command group count: %d", len(groups))

	dir, home := t.TempDir(), t.TempDir()
	for _, groupPath := range groups {
		name := strings.Join(groupPath, " ")
		t.Run(name, func(t *testing.T) {
			args := append(append([]string(nil), groupPath...), "bogus-subcmd")
			res := runSSHCLI(t, dir, home, nil, args...)
			assert.NotEqual(t, 0, res.code, "group %q with unknown subcommand must exit non-zero (stdout=%q)", name, res.stdout)
			wantErr := fmt.Sprintf("unknown command %q for %q", "bogus-subcmd", "scion "+name)
			assert.Contains(t, res.stderr, wantErr, "group %q stderr must report unknown command", name)
		})
	}
}

// TestGroupUnknownSubcommand_TriggerOracle verifies the friction-5a oracle case
// (`scion trigger chat-nonexistent`) and Cobra "Did you mean...?" suggestions.
func TestGroupUnknownSubcommand_TriggerOracle(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()

	t.Run("trigger chat-nonexistent", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "chat-nonexistent")
		assert.NotEqual(t, 0, res.code, "stdout=%q", res.stdout)
		assert.Contains(t, res.stderr, `unknown command "chat-nonexistent" for "scion trigger"`)
	})

	t.Run("did you mean suggestion", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "githubb")
		assert.NotEqual(t, 0, res.code, "stdout=%q", res.stdout)
		assert.Contains(t, res.stderr, `unknown command "githubb" for "scion trigger"`)
		assert.Contains(t, res.stderr, "Did you mean this?")
		assert.Contains(t, res.stderr, "\tgithub\n")
		assert.NotContains(t, res.stderr, "\ufffd")
	})

	t.Run("root unknown command did you mean suggestion has no replacement char", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "triggerr")
		assert.NotEqual(t, 0, res.code, "stdout=%q", res.stdout)
		assert.Contains(t, res.stderr, `unknown command "triggerr" for "scion"`)
		assert.Contains(t, res.stderr, "Did you mean this?")
		assert.Contains(t, res.stderr, "\ttrigger\n")
		assert.NotContains(t, res.stderr, "\ufffd")
	})
}

// TestGroupUnknownSubcommand_Regressions covers bare group invocations,
// --help/-h, nested groups, runnable leaves with positional args, and agent mode.
func TestGroupUnknownSubcommand_Regressions(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()

	t.Run("bare trigger prints help and exits 0", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger")
		assert.Equal(t, 0, res.code, "stderr=%q", res.stderr)
		assert.Contains(t, res.stdout, "Usage:")
	})

	t.Run("trigger --help exits 0", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "--help")
		assert.Equal(t, 0, res.code, "stderr=%q", res.stderr)
		assert.Contains(t, res.stdout, "Usage:")
	})

	t.Run("trigger -h exits 0", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "-h")
		assert.Equal(t, 0, res.code, "stderr=%q", res.stderr)
		assert.Contains(t, res.stdout, "Usage:")
	})

	t.Run("bare nested group trigger github prints help and exits 0", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "github")
		assert.Equal(t, 0, res.code, "stderr=%q", res.stderr)
		assert.Contains(t, res.stdout, "Usage:")
	})

	t.Run("nested group trigger github bogus errors non-zero", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "github", "bogus")
		assert.NotEqual(t, 0, res.code, "stdout=%q", res.stdout)
		assert.Contains(t, res.stderr, `unknown command "bogus" for "scion trigger github"`)
	})

	t.Run("nested group trigger github bogus --help errors non-zero", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "trigger", "github", "bogus", "--help")
		assert.NotEqual(t, 0, res.code, "stdout=%q", res.stdout)
		assert.Contains(t, res.stderr, `unknown command "bogus" for "scion trigger github"`)
	})

	t.Run("runnable leaf with positional args still works", func(t *testing.T) {
		res := runSSHCLI(t, dir, home, nil, "help", "trigger")
		assert.Equal(t, 0, res.code, "stderr=%q", res.stderr)
		assert.Contains(t, res.stdout, "Usage:")

		// A runnable leaf under a nested group accepting a positional file path
		// must reach its RunE rather than being rejected as an unknown command.
		resLeaf := runSSHCLI(t, dir, home, nil, "project", "bundle", "validate", filepath.Join(dir, "does-not-exist.tar.gz"))
		assert.NotEqual(t, 0, resLeaf.code)
		assert.NotContains(t, resLeaf.stderr, "unknown command")
	})
}

// TestGroupUnknownSubcommand_HiddenAndWindowsGate verifies that:
//   - hidden groups still reject unknown subcommands without revealing hidden
//     subcommand names in suggestions;
//   - Windows-gated groups keep their Windows refusal when
//     applyPlatformRestrictions runs after the generic group guard.
func TestGroupUnknownSubcommand_HiddenAndWindowsGate(t *testing.T) {
	t.Run("hidden group rejects unknown without leaking hidden children", func(t *testing.T) {
		root := &cobra.Command{Use: "scion", SilenceErrors: true, SilenceUsage: true}
		hiddenGroup := &cobra.Command{Use: "secret-group", Hidden: true}
		hiddenGroup.AddCommand(
			&cobra.Command{Use: "visible-leaf", Run: func(*cobra.Command, []string) {}},
			&cobra.Command{Use: "hidden-leaf", Hidden: true, Run: func(*cobra.Command, []string) {}},
		)
		root.AddCommand(hiddenGroup)

		rejectUnknownSubcommandsInTree(root)

		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)

		// Typo close to hidden-leaf must NOT suggest hidden-leaf.
		root.SetArgs([]string{"secret-group", "hidden-lea"})
		err := root.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown command "hidden-lea" for "scion secret-group"`)
		assert.NotContains(t, err.Error(), "hidden-leaf", "must not reveal hidden subcommand name")

		// Typo close to visible-leaf DOES suggest visible-leaf.
		root.SetArgs([]string{"secret-group", "visible-lea"})
		err = root.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown command "visible-lea" for "scion secret-group"`)
		assert.Contains(t, err.Error(), "Did you mean this?")
		assert.Contains(t, err.Error(), "\tvisible-leaf\n")
	})

	t.Run("windows-gated groups keep their gating", func(t *testing.T) {
		root := cloneCommandForModeExec(rootCmd)
		root.SilenceErrors = true
		root.SilenceUsage = true
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)

		rejectUnknownSubcommandsInTree(root)
		applyPlatformRestrictions(root, "windows")

		// Gated group: still refused with errUnsupportedOnWindows, not unknown command.
		root.SetArgs([]string{"server", "bogus-subcmd"})
		err := root.Execute()
		require.Error(t, err)
		assert.True(t, errors.Is(err, errUnsupportedOnWindows), "got %v", err)

		// Allowed group on Windows: still rejects unknown subcommand.
		root.SetArgs([]string{"trigger", "bogus-subcmd"})
		err = root.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown command "bogus-subcmd" for "scion trigger"`)
	})
}

// TestGroupUnknownSubcommand_BuiltBinaryExitCode compiles and invokes the real
// cmd/scion binary end-to-end so any main-level exit-0 swallow is caught.
func TestGroupUnknownSubcommand_BuiltBinaryExitCode(t *testing.T) {
	binName := "scion"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	bin := filepath.Join(t.TempDir(), binName)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", bin, "./scion")
	buildOut, err := build.CombinedOutput()
	require.NoError(t, err, "go build ./scion failed:\n%s", string(buildOut))

	dir, home := t.TempDir(), t.TempDir()
	runBin := func(extraEnv []string, args ...string) (int, string, string) {
		t.Helper()
		c := exec.CommandContext(ctx, bin, args...)
		c.Dir = dir
		c.Env = append([]string{"PATH=/nonexistent", "HOME=" + home}, extraEnv...)
		var outb, errb bytes.Buffer
		c.Stdout = &outb
		c.Stderr = &errb
		runErr := c.Run()
		code := 0
		var exitErr *exec.ExitError
		if runErr != nil {
			if errors.As(runErr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				t.Fatalf("running built scion %v: %v", args, runErr)
			}
		}
		return code, outb.String(), errb.String()
	}

	code, stdout, stderr := runBin(nil, "trigger", "chat-nonexistent")
	assert.NotEqual(t, 0, code, "built binary must exit non-zero (stdout=%q)", stdout)
	assert.Contains(t, stderr, `unknown command "chat-nonexistent" for "scion trigger"`)

	code, stdout, stderr = runBin(nil, "trigger", "github", "bogus")
	assert.NotEqual(t, 0, code, "built binary must exit non-zero for nested group (stdout=%q)", stdout)
	assert.Contains(t, stderr, `unknown command "bogus" for "scion trigger github"`)

	code, stdout, stderr = runBin(nil, "trigger")
	assert.Equal(t, 0, code, "bare trigger must exit 0 (stderr=%q)", stderr)
	assert.Contains(t, stdout, "Usage:")

	// Agent mode: unknown subcommand fails with unknown command, and a
	// subcommand removed in agent mode fails with "not available in agent mode".
	agentEnv := []string{"SCION_CLI_MODE=agent"}
	code, stdout, stderr = runBin(agentEnv, "trigger", "bogus-subcmd")
	assert.NotEqual(t, 0, code, "agent mode unknown subcommand must exit non-zero (stdout=%q)", stdout)
	assert.Contains(t, stderr, `unknown command "bogus-subcmd" for "scion trigger"`)

	code, stdout, stderr = runBin(agentEnv, "trigger", "github", "settings")
	assert.NotEqual(t, 0, code, "agent mode removed subcommand must exit non-zero (stdout=%q)", stdout)
	assert.Contains(t, stderr, `command "scion trigger github settings" is not available in agent mode`)
}
