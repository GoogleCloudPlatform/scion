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

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func fullBrokerAgentConfig() BrokerAgentConfig {
	return BrokerAgentConfig{
		Template:            "tmpl",
		HarnessConfig:       "claude",
		HarnessAuth:         "api-key",
		HarnessConfigSource: "template",
		Image:               "img:resolved",
		Profile:             "prof",
		Runtime:             "kubernetes",
	}
}

func TestApplyBrokerAgentConfig_WritesEveryResolvedValue(t *testing.T) {
	a := &Agent{AppliedConfig: &AgentAppliedConfig{HarnessConfig: "pre"}}
	ApplyBrokerAgentConfig(a, fullBrokerAgentConfig())
	assert.Empty(t, a.Template, "broker report must not set an empty hub template")
	assert.Equal(t, "kubernetes", a.Runtime)
	assert.Equal(t, "claude", a.AppliedConfig.HarnessConfig)
	assert.Equal(t, "api-key", a.AppliedConfig.HarnessAuth)
	assert.Equal(t, "template", a.AppliedConfig.HarnessConfigSource)
	assert.Equal(t, "img:resolved", a.AppliedConfig.Image)
	assert.Equal(t, "prof", a.AppliedConfig.Profile)
}

func TestApplyBrokerAgentConfig_EmptyValuesKeepRecorded(t *testing.T) {
	recorded := AgentAppliedConfig{
		HarnessConfig: "h", HarnessAuth: "a", HarnessConfigSource: "s", Image: "i", Profile: "p",
	}
	cfg := recorded
	a := &Agent{Template: "t", Runtime: "docker", AppliedConfig: &cfg}
	ApplyBrokerAgentConfig(a, BrokerAgentConfig{})
	assert.Equal(t, "t", a.Template)
	assert.Equal(t, "docker", a.Runtime)
	assert.Equal(t, recorded, *a.AppliedConfig)
}

func TestApplyBrokerAgentConfig_NilAppliedConfigSkipsAppliedFields(t *testing.T) {
	a := &Agent{}
	ApplyBrokerAgentConfig(a, fullBrokerAgentConfig())
	assert.Nil(t, a.AppliedConfig, "no AppliedConfig is created")
	assert.Empty(t, a.Template, "broker report must not set an empty hub template")
	assert.Equal(t, "kubernetes", a.Runtime)
}

func TestApplyBrokerAgentConfig_PinnedAgentKeepsProfile(t *testing.T) {
	a := &Agent{
		PinnedRuntimeTargetID: "target-1",
		AppliedConfig: &AgentAppliedConfig{
			Profile:      "pinned",
			CreateInputs: &AgentCreateInputs{},
		},
	}
	ApplyBrokerAgentConfig(a, fullBrokerAgentConfig())
	assert.Equal(t, "pinned", a.AppliedConfig.Profile)
	assert.Empty(t, a.AppliedConfig.CreateInputs.Profile, "pinned agent must not record a broker profile in CreateInputs")
	assert.Equal(t, "img:resolved", a.AppliedConfig.Image, "the other values are still written")
}

func TestApplyBrokerAgentConfig_RecordsCreateInputsProfileWhenEmpty(t *testing.T) {
	t.Run("fills empty CreateInputs.Profile", func(t *testing.T) {
		a := &Agent{
			AppliedConfig: &AgentAppliedConfig{
				CreateInputs: &AgentCreateInputs{},
			},
		}
		ApplyBrokerAgentConfig(a, BrokerAgentConfig{Profile: "remote"})
		assert.Equal(t, "remote", a.AppliedConfig.Profile)
		assert.Equal(t, "remote", a.AppliedConfig.CreateInputs.Profile)
	})

	t.Run("does not overwrite existing CreateInputs.Profile", func(t *testing.T) {
		a := &Agent{
			AppliedConfig: &AgentAppliedConfig{
				Profile:      "original",
				CreateInputs: &AgentCreateInputs{Profile: "original"},
			},
		}
		ApplyBrokerAgentConfig(a, BrokerAgentConfig{Profile: "echoed"})
		assert.Equal(t, "echoed", a.AppliedConfig.Profile)
		assert.Equal(t, "original", a.AppliedConfig.CreateInputs.Profile)
	})
}

func TestApplyBrokerAgentConfig_PreservesShellHarnessConfig(t *testing.T) {
	t.Run("applied shell marker resists disagreeing broker report", func(t *testing.T) {
		a := &Agent{
			ID:            "shell-1",
			HarnessConfig: "shell",
			AppliedConfig: &AgentAppliedConfig{HarnessConfig: "shell"},
		}
		ApplyBrokerAgentConfig(a, fullBrokerAgentConfig())
		assert.Equal(t, "shell", a.AppliedConfig.HarnessConfig)
		assert.Equal(t, "img:resolved", a.AppliedConfig.Image)
		assert.Equal(t, "kubernetes", a.Runtime)
	})

	t.Run("column-only shell marker resists disagreeing broker report", func(t *testing.T) {
		a := &Agent{
			ID:            "shell-2",
			HarnessConfig: "shell",
			AppliedConfig: &AgentAppliedConfig{},
		}
		ApplyBrokerAgentConfig(a, fullBrokerAgentConfig())
		assert.Equal(t, "shell", a.AppliedConfig.HarnessConfig)
	})

	t.Run("non-shell agent still adopts broker harness config", func(t *testing.T) {
		a := &Agent{
			ID:            "llm-1",
			HarnessConfig: "gemini",
			AppliedConfig: &AgentAppliedConfig{HarnessConfig: "gemini"},
		}
		ApplyBrokerAgentConfig(a, fullBrokerAgentConfig())
		assert.Equal(t, "claude", a.AppliedConfig.HarnessConfig)
	})
}

func TestApplyBrokerAgentConfig_PreservesHubTemplate(t *testing.T) {
	t.Run("non-empty hub template is not overwritten by broker report", func(t *testing.T) {
		a := &Agent{
			ID:            "agent-1",
			Template:      "hub-template",
			AppliedConfig: &AgentAppliedConfig{},
		}
		ApplyBrokerAgentConfig(a, BrokerAgentConfig{
			Template: "broker-template",
			Runtime:  "docker",
		})
		assert.Equal(t, "hub-template", a.Template)
		assert.Equal(t, "docker", a.Runtime)
	})

	t.Run("empty hub template is not filled by broker report", func(t *testing.T) {
		a := &Agent{
			ID:            "agent-2",
			Template:      "",
			AppliedConfig: &AgentAppliedConfig{},
		}
		ApplyBrokerAgentConfig(a, BrokerAgentConfig{
			Template: "broker-template",
			Runtime:  "docker",
		})
		assert.Empty(t, a.Template)
		assert.Equal(t, "docker", a.Runtime)
	})
}
