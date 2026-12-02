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

package hub

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestSCMCredentialKeysForSkills pins multi-provider credential key derivation
// behind scm.multi_provider: when off, only GitHub refs emit keys (byte-identical
// to ghCredentialKeysForSkills); when on, gl://, ado://, bb://, and their HTTPS
// web URLs emit their provider-scoped scmauth.Keys(repo) and DefaultKey(provider),
// and ?token= names record their provider in tokenOnly unless also a convention key.
func TestSCMCredentialKeysForSkills(t *testing.T) {
	for _, tc := range []struct {
		name          string
		multiProvider bool
		uris          []string
		wantKeys      []string
		wantTokenOnly map[string][]scm.Provider
	}{
		{
			name:          "experiment_off_ignores_non_github_refs",
			multiProvider: false,
			uris: []string{
				"gl://acme/tools/review",
				"ado://org/proj/repo/review",
				"bb://ws/repo/review",
				"https://gitlab.com/acme/tools/-/tree/main/skills/review",
				"https://dev.azure.com/org/proj/_git/repo?path=/skills/review&version=GBmain",
				"https://bitbucket.org/ws/repo/src/main/skills/review",
			},
			wantKeys:      nil,
			wantTokenOnly: nil,
		},
		{
			name:          "experiment_off_github_unchanged",
			multiProvider: false,
			uris: []string{
				"gh://acme/tools/review",
				"gl://acme/tools/review",
				"gh://beta/repo/deploy?token=BETA_TOKEN",
			},
			wantKeys:      []string{"BETA_TOKEN", "GH_ACME", "GH_ACME__TOOLS", "GITHUB_TOKEN"},
			wantTokenOnly: map[string][]scm.Provider{"BETA_TOKEN": {scm.GitHub}},
		},
		{
			name:          "gitlab_top_level_shorthand",
			multiProvider: true,
			uris:          []string{"gl://acme-org/my.repo/review@v1"},
			wantKeys:      []string{"GITLAB_TOKEN", "GL_ACME_ORG", "GL_ACME_ORG__MY_REPO"},
			wantTokenOnly: nil,
		},
		{
			name:          "gitlab_nested_subgroup_shorthand",
			multiProvider: true,
			uris:          []string{"gl://grp/sub/proj//review"},
			wantKeys:      []string{"GITLAB_TOKEN", "GL_GRP", "GL_GRP__SUB", "GL_GRP__SUB__PROJ"},
			wantTokenOnly: nil,
		},
		{
			name:          "gitlab_web_url",
			multiProvider: true,
			uris:          []string{"https://gitlab.com/grp/sub/proj/-/tree/main/skills/review"},
			wantKeys:      []string{"GITLAB_TOKEN", "GL_GRP", "GL_GRP__SUB", "GL_GRP__SUB__PROJ"},
			wantTokenOnly: nil,
		},
		{
			name:          "ado_shorthand",
			multiProvider: true,
			uris:          []string{"ado://my-org/my-proj/my-repo/review"},
			wantKeys:      []string{"ADO_MY_ORG", "ADO_MY_ORG__MY_PROJ", "ADO_MY_ORG__MY_PROJ__MY_REPO", "AZURE_DEVOPS_EXT_PAT"},
			wantTokenOnly: nil,
		},
		{
			name:          "ado_web_url",
			multiProvider: true,
			uris:          []string{"https://dev.azure.com/my-org/my-proj/_git/my-repo?path=/skills/review&version=GBmain"},
			wantKeys:      []string{"ADO_MY_ORG", "ADO_MY_ORG__MY_PROJ", "ADO_MY_ORG__MY_PROJ__MY_REPO", "AZURE_DEVOPS_EXT_PAT"},
			wantTokenOnly: nil,
		},
		{
			name:          "bitbucket_shorthand",
			multiProvider: true,
			uris:          []string{"bb://my-ws/my-repo/review@main"},
			wantKeys:      []string{"BB_MY_WS", "BB_MY_WS__MY_REPO", "BITBUCKET_TOKEN"},
			wantTokenOnly: nil,
		},
		{
			name:          "bitbucket_web_url",
			multiProvider: true,
			uris:          []string{"https://bitbucket.org/my-ws/my-repo/src/main/skills/review"},
			wantKeys:      []string{"BB_MY_WS", "BB_MY_WS__MY_REPO", "BITBUCKET_TOKEN"},
			wantTokenOnly: nil,
		},
		{
			name:          "token_param_records_provider_only",
			multiProvider: true,
			uris: []string{
				"gl://acme/tools/review?token=GL_CUSTOM",
				"ado://org/proj/repo/review?token=ADO_CUSTOM",
				"bb://ws/repo/review?token=BB_CUSTOM",
			},
			wantKeys: []string{"ADO_CUSTOM", "BB_CUSTOM", "GL_CUSTOM"},
			wantTokenOnly: map[string][]scm.Provider{
				"GL_CUSTOM":  {scm.GitLab},
				"ADO_CUSTOM": {scm.AzureDevOps},
				"BB_CUSTOM":  {scm.Bitbucket},
			},
		},
		{
			name:          "token_param_overlapping_convention_key_not_token_only",
			multiProvider: true,
			uris: []string{
				"gl://acme/tools/a",
				"gl://other/repo/b?token=GL_ACME",
				"gl://other/repo/c?token=GITLAB_TOKEN",
			},
			wantKeys:      []string{"GITLAB_TOKEN", "GL_ACME", "GL_ACME__TOOLS"},
			wantTokenOnly: nil,
		},
		{
			name:          "cross_provider_convention_overlap_not_exempt",
			multiProvider: true,
			uris: []string{
				"gl://grp/p/a",
				"bb://ws/r/s?token=GL_GRP",
			},
			wantKeys:      []string{"GITLAB_TOKEN", "GL_GRP", "GL_GRP__P"},
			wantTokenOnly: map[string][]scm.Provider{"GL_GRP": {scm.Bitbucket}},
		},
		{
			name:          "mixed_providers_deduplicated",
			multiProvider: true,
			uris: []string{
				"gh://acme/tools/a",
				"gl://acme/tools/b",
				"ado://org/proj/repo/c",
				"bb://ws/repo/d",
				"skill://scion/global/test@1.0.0",
			},
			wantKeys: []string{
				"ADO_ORG", "ADO_ORG__PROJ", "ADO_ORG__PROJ__REPO", "AZURE_DEVOPS_EXT_PAT",
				"BB_WS", "BB_WS__REPO", "BITBUCKET_TOKEN",
				"GH_ACME", "GH_ACME__TOOLS", "GITHUB_TOKEN",
				"GITLAB_TOKEN", "GL_ACME", "GL_ACME__TOOLS",
			},
			wantTokenOnly: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refs []api.SkillReference
			for _, u := range tc.uris {
				refs = append(refs, api.SkillReference{URI: u})
			}
			keys, tokenOnly, _ := scmCredentialKeysForSkills(refs, tc.multiProvider)
			assert.Equal(t, tc.wantKeys, keys)
			assert.Equal(t, tc.wantTokenOnly, tokenOnly)
		})
	}
}

// TestCapabilitiesFromStrings_SCMSkillProviders verifies that registration
// capability strings ("scmSkillProvider:<provider>") parse into
// store.BrokerCapabilities.SCMSkillProviders, deduplicate, ignore empty
// suffixes, and match runtimebroker.StaticCapabilityNames.
func TestCapabilitiesFromStrings_SCMSkillProviders(t *testing.T) {
	fromStatic := capabilitiesFromStrings(runtimebroker.StaticCapabilityNames(nil))
	assert.Equal(t, runtimebroker.SCMSkillProviders(), fromStatic.SCMSkillProviders)

	caps := capabilitiesFromStrings([]string{
		"scmSkillProvider:gitlab",
		"scmSkillProvider:azuredevops",
		"scmSkillProvider:bitbucket",
		"scmSkillProvider:gitlab",
		"scmSkillProvider:",
	})
	assert.Equal(t, []string{"gitlab", "azuredevops", "bitbucket"}, caps.SCMSkillProviders)
}

func TestSCMSkillProvidersForRefs(t *testing.T) {
	refs := []api.SkillReference{
		{URI: "gh://acme/tools/a"},
		{URI: "skill://scion/global/test@1.0.0"},
		{URI: "gcp-skill://reg/skill"},
		{URI: "gl://acme/tools/b"},
		{URI: "https://gitlab.com/other/repo/-/tree/main/skills/c"},
		{URI: "https://dev.azure.com/org/proj/_git/repo?path=/skills/d"},
		{URI: "bb://ws/repo/e"},
	}
	assert.Equal(t, []string{"azuredevops", "bitbucket", "gitlab"}, scmSkillProvidersForRefs(refs))

	ghOnly := []api.SkillReference{
		{URI: "gh://acme/tools/a"},
		{URI: "https://github.com/acme/tools/tree/main/skills/b"},
		{URI: "skill://scion/global/test@1.0.0"},
	}
	assert.Empty(t, scmSkillProvidersForRefs(ghOnly))
}

type scmPrecheckBrokerStore struct {
	store.Store
	broker *store.RuntimeBroker
	calls  int
}

func (s *scmPrecheckBrokerStore) GetRuntimeBroker(_ context.Context, _ string) (*store.RuntimeBroker, error) {
	s.calls++
	return s.broker, nil
}

func TestSCMSkillProviderPrecheck_ExperimentOffNoOp(t *testing.T) {
	st := &scmPrecheckBrokerStore{
		broker: &store.RuntimeBroker{
			ID:           "broker-1",
			Name:         "old-broker",
			Capabilities: &store.BrokerCapabilities{SCMSkillProviders: nil},
		},
	}
	d, _ := newProvisionCredsDispatcher(nil)
	d.store = st
	d.SetSkillRefLister(provisionSkillRefs("gl://acme/tools/review", "ado://org/proj/repo/s", "bb://ws/repo/s"))
	agent := &store.Agent{ID: "a1", ProjectID: "p1", RuntimeBrokerID: "broker-1"}

	// Experiment off (provider nil): must return nil without querying the broker.
	require.NoError(t, d.scmSkillProviderPrecheck(context.Background(), agent))
	assert.Zero(t, st.calls, "experiment-off precheck must not query store")

	// Control: with experiment enabled on the exact same dispatcher and old broker,
	// precheck must refuse with LaunchCodeSkillSchemeUnsupportedByBroker.
	d.SetSCMMultiProviderEnabledProvider(func() bool { return true })
	err := d.scmSkillProviderPrecheck(context.Background(), agent)
	require.Error(t, err)
	var refusal *RuntimeTargetRefusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, api.LaunchCodeSkillSchemeUnsupportedByBroker, refusal.Code)
	assert.Equal(t, 1, st.calls)
}
