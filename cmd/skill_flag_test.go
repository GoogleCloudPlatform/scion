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
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkillFlag_RegisteredAsStringArray(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string
		got  string
	}{
		{"start", "skill", startCmd.Flags().Lookup("skill").Value.Type()},
		{"create", "skill", createCmd.Flags().Lookup("skill").Value.Type()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, "stringArray", tc.got, "--%s on %s must use StringArrayVar so commas are preserved", tc.flag, tc.name)
		})
	}
}

func TestApplySkillFlags(t *testing.T) {
	resetHubStartGlobals(t)

	t.Run("no flags returns nil unchanged", func(t *testing.T) {
		skillFlags = nil
		got, err := applySkillFlags(nil)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("appends trimmed URIs and allocates config when nil", func(t *testing.T) {
		skillFlags = []string{"  gh://org/repo/review@main  ", "skill://scion/global/audit"}
		got, err := applySkillFlags(nil)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, []api.SkillReference{
			{URI: "gh://org/repo/review@main"},
			{URI: "skill://scion/global/audit"},
		}, got.Skills)
	})

	t.Run("appends to existing config skills without replacing", func(t *testing.T) {
		skillFlags = []string{"gh://org/repo/extra@v2"}
		base := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "skill://scion/global/base@^1.0", Optional: true},
			},
		}
		got, err := applySkillFlags(base)
		require.NoError(t, err)
		assert.Equal(t, []api.SkillReference{
			{URI: "skill://scion/global/base@^1.0", Optional: true},
			{URI: "gh://org/repo/extra@v2"},
		}, got.Skills)
	})

	t.Run("empty or whitespace skill returns usage error", func(t *testing.T) {
		for _, bad := range []string{"", "   ", "\t"} {
			skillFlags = []string{"my-skill", bad}
			_, err := applySkillFlags(nil)
			require.Error(t, err)
			var ue *usageError
			assert.ErrorAs(t, err, &ue)
			assert.Contains(t, err.Error(), "--skill")
		}
	})
}

func TestLoadCreateInlineConfig_ConfigPlusSkillFlagsAdditive(t *testing.T) {
	resetHubStartGlobals(t)
	origConfigPath := inlineConfigPath
	origModel := modelFlag
	origThinking := thinkingLevelFlag
	origSourceTag := sourceTagFlag
	t.Cleanup(func() {
		inlineConfigPath = origConfigPath
		modelFlag = origModel
		thinkingLevelFlag = origThinking
		sourceTagFlag = origSourceTag
	})
	modelFlag = ""
	thinkingLevelFlag = ""
	sourceTagFlag = ""

	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "agent.yaml")
	require.NoError(t, os.WriteFile(cfgFile, []byte("skills:\n  - uri: skill://scion/global/from-file\n"), 0o644))

	inlineConfigPath = cfgFile
	skillFlags = []string{"gh://org/repo/from-flag@main"}

	got, err := loadCreateInlineConfig(nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []api.SkillReference{
		{URI: "skill://scion/global/from-file"},
		{URI: "gh://org/repo/from-flag@main"},
	}, got.Skills)
}

func TestStartAndCreateAgentViaHub_SendsSkillsOnWire(t *testing.T) {
	resetHubStartGlobals(t)
	const projectID, agentName = "proj-skills", "skill-agent"

	skillFlags = []string{"gh://org/repo/first@main", "skill://scion/global/second"}
	inlineCfg, err := applySkillFlags(nil)
	require.NoError(t, err)

	t.Run("start", func(t *testing.T) {
		stub := newHubStartStub(t, projectID, agentName, "")
		var startErr error
		captureStdIO(t, func() {
			startErr = startAgentViaHub(nil, stub.hubCtx(t, projectID), agentName, "", false, inlineCfg)
		})
		require.NoError(t, startErr)
		require.Equal(t, 1, stub.createCalls)

		cfgMap, ok := stub.createBody["config"].(map[string]interface{})
		require.True(t, ok, "expected config object on wire, got: %#v", stub.createBody)
		skillsRaw, ok := cfgMap["skills"].([]interface{})
		require.True(t, ok, "expected config.skills array on wire, got: %#v", cfgMap)
		require.Len(t, skillsRaw, 2)
		assert.Equal(t, "gh://org/repo/first@main", skillsRaw[0].(map[string]interface{})["uri"])
		assert.Equal(t, "skill://scion/global/second", skillsRaw[1].(map[string]interface{})["uri"])
	})

	t.Run("create", func(t *testing.T) {
		stub := newHubStartStub(t, projectID, agentName, "")
		var createErr error
		captureStdIO(t, func() {
			createErr = createAgentViaHub(stub.hubCtx(t, projectID), agentName, "", inlineCfg)
		})
		require.NoError(t, createErr)
		require.Equal(t, 1, stub.createCalls)

		cfgMap, ok := stub.createBody["config"].(map[string]interface{})
		require.True(t, ok, "expected config object on wire, got: %#v", stub.createBody)
		skillsRaw, ok := cfgMap["skills"].([]interface{})
		require.True(t, ok, "expected config.skills array on wire, got: %#v", cfgMap)
		require.Len(t, skillsRaw, 2)
		assert.Equal(t, "gh://org/repo/first@main", skillsRaw[0].(map[string]interface{})["uri"])
		assert.Equal(t, "skill://scion/global/second", skillsRaw[1].(map[string]interface{})["uri"])
	})
}
