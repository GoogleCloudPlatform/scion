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

// Goal: Verify image volumes across operator and harness configuration.
// Why: The schema, Koanf and strict flat settings use different decoders.
// Invariants: No external resources; exercise the actual load and merge paths.
package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/require"
)

const enterpriseHarnessYAML = `harness_configs:
  claude-enterprise:
    harness: claude
    image: us-docker.pkg.dev/my-org/stacks/go-python-base:2026.12
    volumes:
      - type: image
        source: us-docker.pkg.dev/my-org/cli-bundles/claude-cli:v2.1.x
        target: /opt/scion-harness
        read_only: true
        # Optional: Always | IfNotPresent | Never (defaults to K8s/harness pull policy)
        pull_policy: IfNotPresent
    env:
      PATH: "/opt/scion-harness/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
`

// Goal: Accept the #7849 example and preserve each volume through profile merge.
// Why: Weak decoding normally turns both absent and false into a zero bool.
// Invariants: Omitted pull policy stays empty until Kubernetes knows the container policy.
func TestImageVolumeHarnessAndProfile(t *testing.T) {
	const profile = `profiles:
  k8s:
    runtime: kubernetes
    volumes: [{type: image, source: tools, target: /tools}]
    harness_overrides:
      claude-enterprise:
        volumes: [{type: image, source: corpora, target: /corpora}]
`
	for _, state := range []string{"true", "omitted", "false", "null"} {
		line := "        read_only: " + state + "\n"
		if state == "omitted" {
			line = ""
		}
		doc := []byte("schema_version: \"1\"\n" + strings.Replace(enterpriseHarnessYAML, "        read_only: true\n", line, 1) + profile)
		valid := state == "true" || state == "omitted"
		errs, err := ValidateSettings(doc, "1")
		require.NoError(t, err)
		require.Equal(t, valid, len(errs) == 0, "%s: %v", state, errs)
		k := koanf.New(".")
		require.NoError(t, k.Load(rawbytes.Provider(doc), yaml.Parser()))
		var settings VersionedSettings
		require.NoError(t, unmarshalVersionedSettings(k, &settings))
		hc, err := settings.ResolveHarnessConfig("k8s", "claude-enterprise")
		require.NoError(t, err)
		require.Len(t, hc.Volumes, 3)
		require.Equal(t, valid, hc.Volumes[0].Validate() == nil, state)
		require.Equal(t, "IfNotPresent", hc.Volumes[0].PullPolicy)
		require.Contains(t, hc.Env["PATH"], "/opt/scion-harness/bin:")
		for _, v := range hc.Volumes[1:] {
			require.NoError(t, v.Validate())
			require.Empty(t, v.PullPolicy)
		}
	}
}

// Goal: Require matching strict and weak decode semantics in flat settings.
// Why: Server startup compares the two representations of operator defaults.
// Invariants: Neither path drops writable intent or a misspelled field.
func TestImageVolumeFlatDefaults(t *testing.T) {
	const doc = `server:
  broker:
    instances:
      - key: cluster
        name: cluster
        runtime_target: {type: kubernetes}
        agent_defaults:
          volumes: [{type: image, source: tools, target: /tools}]
          harness_overrides:
            claude:
              volumes: [{type: image, source: sdk, target: /sdk}]
`
	for _, extra := range []string{"", ", read_only: false", ", read_only: null", ", unknown: true"} {
		data := []byte(strings.Replace(doc, "target: /sdk", "target: /sdk"+extra, 1))
		k := koanf.New(".")
		require.NoError(t, k.Load(rawbytes.Provider(data), yaml.Parser()))
		var settings VersionedSettings
		unused, err := decodeCollectingUnused(k, &settings)
		require.NoError(t, err)
		defaults := settings.Server.Broker.Instances[0].AgentDefaults
		require.True(t, defaults.Volumes[0].ReadOnly)
		require.Equal(t, !strings.Contains(extra, "read_only"), defaults.HarnessOverrides["claude"].Volumes[0].ReadOnly, extra)
		require.Equal(t, strings.Contains(extra, "unknown"), len(unused) > 0, extra)
		raw, _, err := parseServerSectionStrict(data, "settings.yaml")
		require.NoError(t, err)
		instances, err := instancesFromServerSection(raw)
		if extra != "" {
			require.Error(t, err, extra)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, defaults, instances[0].AgentDefaults)
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), data, 0o600))
		gc, found, err := loadServerFromSettingsFile(dir)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, RuntimeBrokerInstancesToGlobal(instances), gc.RuntimeBroker.Instances)
	}
}

// Goal: Default omitted read_only to true across direct YAML harness and template loaders.
// Why: Standalone config.yaml and scion-agent.yaml bypass Koanf and server instance helpers.
// Invariants: Explicit false and null stay false so validation still rejects writable image mounts.
func TestImageVolumeDirectYAMLLoaders(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly string
		wantRO   bool
		wantOK   bool
	}{
		{name: "omitted", readOnly: "", wantRO: true, wantOK: true},
		{name: "true", readOnly: "    read_only: true\n", wantRO: true, wantOK: true},
		{name: "false", readOnly: "    read_only: false\n", wantRO: false, wantOK: false},
		{name: "null", readOnly: "    read_only: null\n", wantRO: false, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harnessDoc := []byte("harness: claude\nimage: base:v1\nvolumes:\n  - type: image\n    source: ghcr.io/org/cli:v1\n    target: /opt/cli\n" + tc.readOnly)
			parsed, err := ParseHarnessConfigYAML(harnessDoc)
			require.NoError(t, err)
			require.Len(t, parsed.Volumes, 1)
			require.Equal(t, tc.wantRO, parsed.Volumes[0].ReadOnly)
			require.Equal(t, tc.wantOK, parsed.Volumes[0].Validate() == nil)

			validated, err := parseValidatedHarnessConfig(harnessDoc)
			if tc.wantOK {
				require.NoError(t, err)
				require.Len(t, validated.Volumes, 1)
				require.True(t, validated.Volumes[0].ReadOnly)
				require.NoError(t, validated.Volumes[0].Validate())
			} else {
				require.Error(t, err)
			}

			tplDoc := []byte("image: base:v1\nvolumes:\n  - type: image\n    source: ghcr.io/org/cli:v1\n    target: /opt/cli\n" + tc.readOnly)
			cfg, err := ParseScionAgentConfig("scion-agent.yaml", tplDoc)
			require.NoError(t, err)
			require.Len(t, cfg.Volumes, 1)
			require.Equal(t, tc.wantRO, cfg.Volumes[0].ReadOnly)
			require.Equal(t, tc.wantOK, cfg.Volumes[0].Validate() == nil)
		})
	}
}
