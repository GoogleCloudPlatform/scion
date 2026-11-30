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

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
)

// TestMCPServerDocsSnippets_LoadAsScionConfig validates every scion-agent.yaml
// snippet in docs-site/src/content/docs/hosted/user/mcp-server.md through the
// real template YAML loader (unmarshalYAMLNormalized), ensuring documented
// secrets and mcp_servers examples stay valid against api.ScionConfig.
func TestMCPServerDocsSnippets_LoadAsScionConfig(t *testing.T) {
	docPath := filepath.Join("..", "..", "docs-site", "src", "content", "docs", "hosted", "user", "mcp-server.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}

	var blocks []string
	lines := strings.Split(string(raw), "\n")
	inYAML := false
	var cur []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inYAML && trimmed == "```yaml" {
			inYAML = true
			cur = nil
			continue
		}
		if inYAML && trimmed == "```" {
			inYAML = false
			block := strings.Join(cur, "\n")
			if strings.Contains(block, "default_harness_config:") {
				blocks = append(blocks, block)
			}
			continue
		}
		if inYAML {
			cur = append(cur, line)
		}
	}

	if len(blocks) < 3 {
		t.Fatalf("expected at least 3 harness scion-agent.yaml snippets in %s, found %d", docPath, len(blocks))
	}

	for i, block := range blocks {
		var cfg api.ScionConfig
		if err := unmarshalYAMLNormalized([]byte(block), &cfg); err != nil {
			t.Errorf("snippet #%d failed to load as api.ScionConfig: %v\n%s", i+1, err, block)
			continue
		}
		if len(cfg.Secrets) == 0 || cfg.Secrets[0].Key == "" {
			t.Errorf("snippet #%d (%s): expected non-empty Secrets[0].Key, got %+v", i+1, cfg.DefaultHarnessConfig, cfg.Secrets)
		}
		for _, sec := range cfg.Secrets {
			if sec.Key == "" {
				t.Errorf("snippet #%d (%s): secret entry has empty key", i+1, cfg.DefaultHarnessConfig)
				continue
			}
			if sec.Type == "" || sec.Type == "environment" {
				target := sec.Target
				if target == "" {
					target = sec.Key
				}
				if secret.IsReservedEnvTarget(target) {
					t.Errorf("snippet #%d (%s): secret %q targets reserved env prefix (rejected by Hub)", i+1, cfg.DefaultHarnessConfig, target)
				}
			}
		}
		if len(cfg.MCPServers) == 0 {
			t.Errorf("snippet #%d (%s): expected non-empty mcp_servers block", i+1, cfg.DefaultHarnessConfig)
			continue
		}
		if err := api.ValidateMCPServers(cfg.MCPServers); err != nil {
			t.Errorf("snippet #%d (%s): ValidateMCPServers failed: %v", i+1, cfg.DefaultHarnessConfig, err)
		}
	}
}
