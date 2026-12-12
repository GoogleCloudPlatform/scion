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

package projecttransfer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"path"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectSettingPortability_TemplateOverridesClassifiedPortable(t *testing.T) {
	sp, ok := ClassifyProjectSetting("scion.dev/template-overrides")
	require.True(t, ok)
	assert.True(t, sp.Portable)
	assert.Equal(t, "templateOverrides", sp.APIKey)
	assert.Equal(t, SettingTypeObject, sp.EffectiveValueType())

	byAPI, ok := PortableSettingByAPIKey("templateOverrides")
	require.True(t, ok)
	assert.Equal(t, "scion.dev/template-overrides", byAPI.AnnotationKey)
}

func TestCollector_ExportsTemplateOverridesAndTracksDependencies(t *testing.T) {
	src := &fakeExportSource{
		project: &store.Project{
			ID:   "proj-1",
			Slug: "demo",
			Name: "Demo",
			Annotations: map[string]string{
				"scion.dev/template-overrides": `{"coordinator":{"harnessConfig":"antigravity","model":"medium"},"developer":{"harnessConfig":"proj-hc","model":"large","thinkingLevel":60}}`,
			},
		},
		templates: []store.Template{
			{ID: "t-1", Slug: "developer", Name: "developer", Scope: store.TemplateScopeProject, ScopeID: "proj-1", Status: store.TemplateStatusActive},
		},
		files: map[string][]projectbundle.FileContent{
			"t-1": {{Path: "scion-agent.yaml", Data: []byte("harness_config: claude\n"), Mode: 0o644}},
		},
		harnessConfigs: []store.HarnessConfig{
			{ID: "hc-1", Slug: "proj-hc", Name: "proj-hc", Harness: "claude", Scope: store.HarnessConfigScopeProject, ScopeID: "proj-1", Status: store.HarnessConfigStatusActive},
		},
		hcFiles: map[string][]projectbundle.FileContent{
			"hc-1": {{Path: "config.yaml", Data: []byte("harness: claude\n"), Mode: 0o644}},
		},
	}

	collector := &Collector{}
	res, err := collector.Collect(context.Background(), src, "proj-1", nil)
	require.NoError(t, err)
	require.NotNil(t, res.Manifest)

	raw, ok := res.Manifest.Settings["templateOverrides"]
	require.True(t, ok, "templateOverrides must be exported in manifest.settings")
	ovMap, ok := raw.(map[string]hubclient.ProjectTemplateOverride)
	require.True(t, ok)
	require.Len(t, ovMap, 2)
	assert.Equal(t, "proj-hc", ovMap["developer"].HarnessConfig)
	assert.Equal(t, "large", ovMap["developer"].Model)
	require.NotNil(t, ovMap["developer"].ThinkingLevel)
	assert.Equal(t, 60, *ovMap["developer"].ThinkingLevel)
	assert.Equal(t, "antigravity", ovMap["coordinator"].HarnessConfig)
	assert.Equal(t, "medium", ovMap["coordinator"].Model)

	// External (non-bundled) template and harness config should be recorded in requirements.
	require.NotNil(t, res.Manifest.Requirements)
	assert.Contains(t, res.Manifest.Requirements.GlobalTemplates, "coordinator")
	assert.Contains(t, res.Manifest.Requirements.GlobalHarnessConfigs, "antigravity")
	assert.NotContains(t, res.Manifest.Requirements.GlobalTemplates, "developer")
	assert.NotContains(t, res.Manifest.Requirements.GlobalHarnessConfigs, "proj-hc")
}

func TestPlanner_RewritesTemplateOverridesOnRenameAndOmit(t *testing.T) {
	b, _ := buildSourceAppFixture(t, map[string]string{
		"scion-project.yaml": `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ov-bundle
  version: 0.1.0
templates:
  - slug: developer
    path: templates/developer
  - slug: reviewer
    path: templates/reviewer
settings:
  templateOverrides:
    developer:
      harnessConfig: antigravity
      model: large
    reviewer:
      model: medium
`,
		"templates/developer/scion-agent.yaml": "harness_config: claude\n",
		"templates/reviewer/scion-agent.yaml":  "harness_config: claude\n",
	}, nil)

	plan, err := Plan(b, ImportRequest{
		Selection: &Selection{Exclude: []string{"template/reviewer"}},
		Resolutions: map[string]string{
			"template/developer": "rename:dev-renamed",
		},
	}, TargetFacts{})
	require.NoError(t, err)
	require.Empty(t, plan.Violations)

	raw, ok := plan.Settings["templateOverrides"]
	require.True(t, ok)
	ovMap, ok := raw.(map[string]hubclient.ProjectTemplateOverride)
	require.True(t, ok)
	assert.NotContains(t, ovMap, "reviewer", "omitted template override entry should be removed")
	assert.NotContains(t, ovMap, "developer", "renamed template override entry should use new slug")
	assert.Equal(t, hubclient.ProjectTemplateOverride{
		HarnessConfig: "antigravity",
		Model:         "large",
	}, ovMap["dev-renamed"])
}

func TestPlanUpgrade_TemplateOverridesThreeWayMergeAndDigest(t *testing.T) {
	oldBundle, oldIdx := buildSourceAppFixture(t, map[string]string{
		"scion-project.yaml": `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ov-app
  version: 0.1.0
application:
  mountName: ov-app
settings:
  templateOverrides:
    developer:
      harnessConfig: antigravity
      model: medium
`,
	}, nil)

	newBundle, newIdx := buildSourceAppFixture(t, map[string]string{
		"scion-project.yaml": `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ov-app
  version: 0.2.0
application:
  mountName: ov-app
settings:
  templateOverrides:
    developer:
      harnessConfig: antigravity
      model: large
`,
	}, nil)

	dOld := ComputeDefaultsDigest(oldBundle.Manifest)
	dNew := ComputeDefaultsDigest(newBundle.Manifest)
	assert.NotEqual(t, dOld, dNew, "defaults digest must change when templateOverrides changes")

	oldCanon, err := json.Marshal(map[string]hubclient.ProjectTemplateOverride{
		"developer": {HarnessConfig: "antigravity", Model: "medium"},
	})
	require.NoError(t, err)
	newCanon, err := json.Marshal(map[string]hubclient.ProjectTemplateOverride{
		"developer": {HarnessConfig: "antigravity", Model: "large"},
	})
	require.NoError(t, err)

	// Unmodified project setting follows new bundle default.
	planFollow, err := PlanUpgrade(oldBundle, oldIdx, newBundle, newIdx, UpgradeFacts{
		CurrentSettings: map[string]string{
			"templateOverrides": string(oldCanon),
		},
	})
	require.NoError(t, err)
	var found *SettingMerge
	for i := range planFollow.Settings {
		if planFollow.Settings[i].Key == "templateOverrides" {
			found = &planFollow.Settings[i]
			break
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, MergeOutcomeFollow, found.Outcome)
	assert.Equal(t, string(newCanon), found.Effective)

	// Locally customized project setting keeps its override.
	customCanon := `{"developer":{"harnessConfig":"claude","model":"extra-large"}}`
	planKeep, err := PlanUpgrade(oldBundle, oldIdx, newBundle, newIdx, UpgradeFacts{
		CurrentSettings: map[string]string{
			"templateOverrides": customCanon,
		},
	})
	require.NoError(t, err)
	found = nil
	for i := range planKeep.Settings {
		if planKeep.Settings[i].Key == "templateOverrides" {
			found = &planKeep.Settings[i]
			break
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, MergeOutcomeKeepOverride, found.Outcome)
	assert.Equal(t, customCanon, found.Effective)
}

func TestPlanUpgrade_TemplateOverridesNonCanonicalYAML(t *testing.T) {
	oldBundle, oldIdx := buildSourceAppFixture(t, map[string]string{
		"scion-project.yaml": `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ov-noncanon-app
  version: 0.1.0
application:
  mountName: ov-noncanon-app
settings:
  templateOverrides:
    " Developer ":
      harnessConfig: " antigravity "
      model: " medium "
      thinkingLevel: null
    unused: {}
`,
	}, nil)

	newBundle, newIdx := buildSourceAppFixture(t, map[string]string{
		"scion-project.yaml": `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ov-noncanon-app
  version: 0.2.0
application:
  mountName: ov-noncanon-app
settings:
  templateOverrides:
    " Developer ":
      harnessConfig: " antigravity "
      model: " large "
      thinkingLevel: null
    pruned:
      harnessConfig: ""
      model: ""
`,
	}, nil)

	canonOldBundle, _ := buildSourceAppFixture(t, map[string]string{
		"scion-project.yaml": `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: ov-noncanon-app
  version: 0.1.0
application:
  mountName: ov-noncanon-app
settings:
  templateOverrides:
    developer:
      harnessConfig: antigravity
      model: medium
`,
	}, nil)

	assert.Equal(t, ComputeDefaultsDigest(canonOldBundle.Manifest), ComputeDefaultsDigest(oldBundle.Manifest),
		"ComputeDefaultsDigest must canonicalize non-canonical templateOverrides YAML")

	storedCanon := `{"developer":{"harnessConfig":"antigravity","model":"medium"}}`
	wantNewCanon := `{"developer":{"harnessConfig":"antigravity","model":"large"}}`

	plan, err := PlanUpgrade(oldBundle, oldIdx, newBundle, newIdx, UpgradeFacts{
		CurrentSettings: map[string]string{
			"templateOverrides": storedCanon,
		},
	})
	require.NoError(t, err)

	var found *SettingMerge
	for i := range plan.Settings {
		if plan.Settings[i].Key == "templateOverrides" {
			found = &plan.Settings[i]
			break
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, MergeOutcomeFollow, found.Outcome, "canonical comparison should follow upgrade rather than pinning keep-override")
	assert.Equal(t, wantNewCanon, found.Effective, "Effective must be canonical compact JSON")
}

func TestCollector_WriteReadPlan_TemplateOverridesYAMLRoundTrip(t *testing.T) {
	src := &fakeExportSource{
		project: &store.Project{
			ID:   "proj-rt",
			Slug: "rt-demo",
			Name: "Round Trip Demo",
			Annotations: map[string]string{
				"scion.dev/template-overrides": `{"developer":{"harnessConfig":"antigravity","model":"large","thinkingLevel":60},"reviewer":{"model":"medium"}}`,
			},
		},
	}

	collector := &Collector{}
	res, err := collector.Collect(context.Background(), src, "proj-rt", nil)
	require.NoError(t, err)

	var archiveBuf bytes.Buffer
	_, err = projectbundle.Write(&archiveBuf, res.Manifest, res.Files, projectbundle.HostedLimits())
	require.NoError(t, err)

	// Inspect raw scion-project.yaml in the archive to confirm camelCase YAML keys
	// and omitempty on zero-value fields.
	gzr, err := gzip.NewReader(bytes.NewReader(archiveBuf.Bytes()))
	require.NoError(t, err)
	defer func() { _ = gzr.Close() }()
	tr := tar.NewReader(gzr)
	var manifestYAML string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if path.Base(hdr.Name) == "scion-project.yaml" {
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			manifestYAML = string(data)
			break
		}
	}
	require.NotEmpty(t, manifestYAML)
	assert.Contains(t, manifestYAML, "harnessConfig: antigravity")
	assert.Contains(t, manifestYAML, "thinkingLevel: 60")
	assert.NotContains(t, manifestYAML, "harnessconfig")
	assert.NotContains(t, manifestYAML, "thinkinglevel")

	// Read bundle back and run Plan.
	bundle, err := projectbundle.Read(bytes.NewReader(archiveBuf.Bytes()), projectbundle.HostedLimits())
	require.NoError(t, err)
	defer func() { _ = bundle.Close() }()

	plan, err := Plan(bundle, ImportRequest{}, TargetFacts{})
	require.NoError(t, err)
	require.Empty(t, plan.Violations)
	require.Contains(t, plan.Settings, "templateOverrides")
}
