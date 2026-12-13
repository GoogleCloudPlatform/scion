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
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHubSecretMigrateCmd_GCPProjectFlagRenamed locks in the rename: the
// local --project flag (GCP project ID) became --gcp-project so it no longer
// shadows the root --project/-g scion-project selector.
func TestHubSecretMigrateCmd_GCPProjectFlagRenamed(t *testing.T) {
	assert.NotNil(t, hubSecretMigrateCmd.Flags().Lookup("gcp-project"), "migrate command should register --gcp-project")
	assertNoLocalProjectFlag(t, hubSecretMigrateCmd)
}

// TestHubSecretMigrateCmd_RootProjectAndGCPProjectFlagsParseIndependently is
// the regression test for the flag shadowing: `-g <scion-project>
// --gcp-project <gcp>` must parse both values into their own variables
// instead of one shadowing the other.
func TestHubSecretMigrateCmd_RootProjectAndGCPProjectFlagsParseIndependently(t *testing.T) {
	origProjectPath, origMigrateProject := projectPath, migrateProject
	defer func() { projectPath, migrateProject = origProjectPath, origMigrateProject }()
	defer resetFlagChanged(hubSecretMigrateCmd.Flags(), "project", "gcp-project")

	err := hubSecretMigrateCmd.ParseFlags([]string{"-g", "my-scion-project", "--gcp-project", "my-gcp-project"})
	require.NoError(t, err)

	assert.Equal(t, "my-scion-project", projectPath)
	assert.Equal(t, "my-gcp-project", migrateProject)
}

// TestHubSecretMigrateCmd_OldProjectFlagHint verifies that
// `migrate ... --project my-gcp` (the pre-rename invocation) produces the
// targeted hint rather than a generic "required flag(s) ... not set" error.
func TestHubSecretMigrateCmd_OldProjectFlagHint(t *testing.T) {
	origProjectPath, origMigrateProject := projectPath, migrateProject
	defer func() { projectPath, migrateProject = origProjectPath, origMigrateProject }()
	defer resetFlagChanged(hubSecretMigrateCmd.Flags(), "project", "gcp-project")

	err := hubSecretMigrateCmd.ParseFlags([]string{"--project", "my-gcp-project"})
	require.NoError(t, err)

	require.NotNil(t, hubSecretMigrateCmd.Args, "migrate command must wire the hint check into Args for it to run before the required-flag check")
	err = hubSecretMigrateCmd.Args(hubSecretMigrateCmd, nil)
	require.Error(t, err)
	assert.Equal(t, gcpProjectFlagHint, err.Error())
}

// TestHubSecretMigrateCmd_NoHintWhenGCPProjectSet ensures the hint only
// fires for the old-flag case, not whenever --project happens to be set
// alongside a correctly-specified --gcp-project.
func TestHubSecretMigrateCmd_NoHintWhenGCPProjectSet(t *testing.T) {
	origProjectPath, origMigrateProject := projectPath, migrateProject
	defer func() { projectPath, migrateProject = origProjectPath, origMigrateProject }()
	defer resetFlagChanged(hubSecretMigrateCmd.Flags(), "project", "gcp-project")

	err := hubSecretMigrateCmd.ParseFlags([]string{"-g", "my-scion-project", "--gcp-project", "my-gcp-project"})
	require.NoError(t, err)

	require.NotNil(t, hubSecretMigrateCmd.Args)
	require.NoError(t, hubSecretMigrateCmd.Args(hubSecretMigrateCmd, nil))
}

// TestHubSecretMigrateCmd_NoHintWhenNoProjectFlags ensures a bare
// invocation, with neither --project nor --gcp-project set, does not
// trigger the hint: that case must fall through to the required-flag check
// instead.
func TestHubSecretMigrateCmd_NoHintWhenNoProjectFlags(t *testing.T) {
	origProjectPath, origMigrateProject := projectPath, migrateProject
	defer func() { projectPath, migrateProject = origProjectPath, origMigrateProject }()
	defer resetFlagChanged(hubSecretMigrateCmd.Flags(), "project", "gcp-project")

	err := hubSecretMigrateCmd.ParseFlags([]string{})
	require.NoError(t, err)

	require.NotNil(t, hubSecretMigrateCmd.Args)
	require.NoError(t, hubSecretMigrateCmd.Args(hubSecretMigrateCmd, nil))
}

// TestHubSecretMigrateCmd_Flags verifies the registered flags and that
// --gcp-project is marked required.
func TestHubSecretMigrateCmd_Flags(t *testing.T) {
	for _, name := range []string{
		"gcp-project",
		"credentials",
		"dry-run",
		"hub-id",
		"timeout",
		"config",
		"keyring-file",
		"keyring-file-allow-world-readable",
	} {
		f := hubSecretMigrateCmd.Flags().Lookup(name)
		require.NotNil(t, f, "missing flag --%s", name)
	}
	gcpFlag := hubSecretMigrateCmd.Flags().Lookup("gcp-project")
	assert.NotEmpty(t, gcpFlag.Annotations[cobra.BashCompOneRequiredFlag], "--gcp-project must be required")
	assert.Nil(t, hubSecretMigrateCmd.Flags().Lookup("force"), "--force is superseded by automatic read-back verification and envelope repair")
}

func TestResolveSecretMigrateHubID_NilConfig(t *testing.T) {
	t.Run("explicit flag", func(t *testing.T) {
		id, err := resolveSecretMigrateHubID("flag-hub-id", nil, false)
		require.NoError(t, err)
		assert.Equal(t, "flag-hub-id", id)
	})

	t.Run("env fallback when not dry-run", func(t *testing.T) {
		t.Setenv("SCION_SERVER_HUB_HUBID", "env-hub-id")
		id, err := resolveSecretMigrateHubID("", nil, false)
		require.NoError(t, err)
		assert.Equal(t, "env-hub-id", id)
	})

	t.Run("env fallback when dry-run", func(t *testing.T) {
		t.Setenv("SCION_SERVER_HUB_HUBID", "env-hub-id")
		id, err := resolveSecretMigrateHubID("", nil, true)
		require.NoError(t, err)
		assert.Equal(t, "env-hub-id", id)
	})

	t.Run("dry-run fails closed without env or persisted id", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("SCION_SERVER_HUB_HUBID", "")
		t.Setenv("K_SERVICE", "")
		_, err := resolveSecretMigrateHubID("", nil, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pass --hub-id explicitly")
	})
}

func TestPrintSecretMigrateHubID_WritesToCommandOutNotStdout(t *testing.T) {
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	printSecretMigrateHubID(cmd, "hub-1", "scion-abc123def456-")

	assert.Equal(t, "Using hub ID: hub-1 (prefix: scion-abc123def456-)\n", buf.String())
}

func TestStripDSNQueryParam(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		key  string
		want string
	}{
		{"no query at all", "file:/tmp/x.db", "mode", "file:/tmp/x.db"},
		{"key alone", "file:/tmp/x.db?mode", "mode", "file:/tmp/x.db"},
		{"key with value among others", "file:/tmp/x.db?mode=rwc&cache=shared", "mode", "file:/tmp/x.db?cache=shared"},
		{"key with value, only param", "file:/tmp/x.db?mode=rwc", "mode", "file:/tmp/x.db"},
		{"similarly-prefixed key is kept", "file:/tmp/x.db?modex=1", "mode", "file:/tmp/x.db?modex=1"},
		{"key not present", "file:/tmp/x.db?cache=shared", "mode", "file:/tmp/x.db?cache=shared"},
		{"key appears twice", "file:/tmp/x.db?mode=ro&cache=shared&mode=rwc", "mode", "file:/tmp/x.db?cache=shared"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, stripDSNQueryParam(c.dsn, c.key))
		})
	}
}
