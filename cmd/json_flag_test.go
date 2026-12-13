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
	"encoding/json"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRootJSONFlag_NoDuplicateLocalDefinitions(t *testing.T) {
	require.NotNil(t, rootCmd.PersistentFlags().Lookup("json"), "rootCmd must register persistent --json flag")

	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, child := range c.Commands() {
			assert.Nil(t, child.LocalNonPersistentFlags().Lookup("json"),
				"command %q must not define a local --json flag (inherits root --json)", child.CommandPath())
			assert.Nil(t, child.PersistentFlags().Lookup("json"),
				"command %q must not define a persistent --json flag (inherits root --json)", child.CommandPath())
			walk(child)
		}
	}
	walk(rootCmd)
}

func TestResolveOutputFormat_JSONAlias(t *testing.T) {
	origFormat, origJSON := outputFormat, outputJSONFlag
	t.Cleanup(func() {
		outputFormat, outputJSONFlag = origFormat, origJSON
	})

	fakeRoot := &cobra.Command{Use: "scion"}
	fakeAttach := &cobra.Command{Use: "attach"}
	fakeLogs := &cobra.Command{Use: "logs"}
	fakeLook := &cobra.Command{Use: "look"}
	fakeServer := &cobra.Command{Use: "server"}
	fakeServerStatus := &cobra.Command{Use: "status"}
	fakeServerStart := &cobra.Command{Use: "start"}
	fakeList := &cobra.Command{Use: "list"}
	fakeStatus := &cobra.Command{Use: "status"}
	fakeServer.AddCommand(fakeServerStatus, fakeServerStart)
	fakeRoot.AddCommand(fakeAttach, fakeLogs, fakeLook, fakeServer, fakeList, fakeStatus)

	t.Run("--json sets outputFormat to json", func(t *testing.T) {
		outputFormat, outputJSONFlag = "", true
		require.NoError(t, resolveOutputFormat(versionCmd))
		assert.Equal(t, "json", outputFormat)
		assert.True(t, isJSONOutput())
	})

	t.Run("--json with --format json is accepted", func(t *testing.T) {
		outputFormat, outputJSONFlag = "json", true
		require.NoError(t, resolveOutputFormat(versionCmd))
		assert.Equal(t, "json", outputFormat)
		assert.True(t, isJSONOutput())
	})

	t.Run("--json with --format plain is refused", func(t *testing.T) {
		outputFormat, outputJSONFlag = "plain", true
		err := resolveOutputFormat(versionCmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot use --json with --format plain")
	})

	t.Run("--json with invalid --format is refused", func(t *testing.T) {
		outputFormat, outputJSONFlag = "yaml", true
		err := resolveOutputFormat(versionCmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid format: yaml")
	})

	t.Run("--json rejected on interactiveOnlyCommands", func(t *testing.T) {
		for _, c := range []*cobra.Command{fakeAttach, fakeLogs, fakeServerStart} {
			outputFormat, outputJSONFlag = "", true
			err := resolveOutputFormat(c)
			require.Error(t, err, "expected error for %s", c.CommandPath())
			assert.Contains(t, err.Error(), "--json is not supported for '"+c.CommandPath()+"'")
		}
	})

	t.Run("--json allowed on server status", func(t *testing.T) {
		outputFormat, outputJSONFlag = "", true
		require.NoError(t, resolveOutputFormat(fakeServerStatus))
		assert.Equal(t, "json", outputFormat)
		assert.True(t, isJSONOutput())
	})

	t.Run("--json is no-op on jsonNoOpCommands", func(t *testing.T) {
		outputFormat, outputJSONFlag = "", true
		require.NoError(t, resolveOutputFormat(fakeLook))
		assert.Empty(t, outputFormat)
		assert.False(t, outputJSONFlag)
		assert.False(t, isJSONOutput())
	})

	t.Run("--format tree allowed on scion list", func(t *testing.T) {
		outputFormat, outputJSONFlag = "tree", false
		require.NoError(t, resolveOutputFormat(fakeList))
		assert.Equal(t, "tree", outputFormat)
		assert.False(t, outputJSONFlag)
		assert.False(t, isJSONOutput())
	})

	t.Run("--format tree --json allowed on scion list", func(t *testing.T) {
		outputFormat, outputJSONFlag = "tree", true
		require.NoError(t, resolveOutputFormat(fakeList))
		assert.Equal(t, "tree", outputFormat)
		assert.True(t, outputJSONFlag)
		assert.True(t, isJSONOutput())
	})

	t.Run("--format plain --json refused on scion list", func(t *testing.T) {
		outputFormat, outputJSONFlag = "plain", true
		err := resolveOutputFormat(fakeList)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot use --json with --format plain")
	})

	t.Run("invalid --format on scion list lists tree in allowed formats", func(t *testing.T) {
		outputFormat, outputJSONFlag = "yaml", false
		err := resolveOutputFormat(fakeList)
		require.Error(t, err)
		assert.Equal(t, "invalid format: yaml (allowed: json, plain, tree)", err.Error())
	})

	t.Run("--format tree rejected on non-list commands", func(t *testing.T) {
		for _, c := range []*cobra.Command{fakeStatus, versionCmd} {
			outputFormat, outputJSONFlag = "tree", false
			err := resolveOutputFormat(c)
			require.Error(t, err, "expected error for %s", c.CommandPath())
			assert.Equal(t, "invalid format: tree (allowed: json, plain)", err.Error())

			outputFormat, outputJSONFlag = "tree", true
			err = resolveOutputFormat(c)
			require.Error(t, err, "expected error for %s with --json", c.CommandPath())
			assert.Equal(t, "invalid format: tree (allowed: json, plain)", err.Error())
		}
	})
}

func TestRootJSONFlag_WhoamiEndToEnd(t *testing.T) {
	isolateRootHook(t)
	t.Setenv("SCION_AGENT_SLUG", "json-flag-agent")
	t.Setenv("SCION_AGENT_NAME", "JSON Flag Agent")
	t.Setenv("SCION_AGENT_ID", "json-flag-id")

	prevCtx, prevSilence := whoamiCmd.Context(), whoamiCmd.SilenceUsage
	t.Cleanup(func() {
		whoamiCmd.SetContext(prevCtx)
		whoamiCmd.SilenceUsage = prevSilence
		for _, name := range []string{"format", "json"} {
			if f := rootCmd.PersistentFlags().Lookup(name); f != nil {
				f.Changed = false
			}
		}
		outputFormat = ""
		outputJSONFlag = false
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})

	var buf bytes.Buffer
	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"whoami", "--json"})
	require.NoError(t, rootCmd.Execute())

	var payload map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &payload), "whoami --json must emit valid JSON: %q", buf.String())
	assert.Equal(t, "json-flag-agent", payload["slug"])
}

func TestRootJSONFlag_ScheduleListInherited(t *testing.T) {
	scheduleList := resolveCommandPath(rootCmd, "schedule.list")
	require.NotNil(t, scheduleList, "schedule list command must exist")
	assert.NotNil(t, scheduleList.InheritedFlags().Lookup("json"), "schedule list must inherit --json from root")
}
