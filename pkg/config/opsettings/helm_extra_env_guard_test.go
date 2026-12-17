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

package opsettings_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// TestHelmExtraEnvGuardsCoverProtectedServerEnvEntries verifies that the
// refusal regexes in the scion-hub and scion-relay Helm chart extraEnv guards
// normalize $name with (upper $name) and match every canonical name and legacy
// alias in config.ServerEnvEntries() under their protected server.* sections.
func TestHelmExtraEnvGuardsCoverProtectedServerEnvEntries(t *testing.T) {
	repoRoot := findRepoRoot(t)

	guards := []struct {
		name             string
		file             string
		defineName       string
		protectedSection []string
	}{
		{
			name:       "scion-hub.assertExtraEnv",
			file:       "deploy/helm/scion-hub/templates/_helpers.tpl",
			defineName: "scion-hub.assertExtraEnv",
			protectedSection: []string{
				"server.database.",
				"server.oidc.",
				"server.oidc_login.",
				"server.secrets.",
			},
		},
		{
			name:       "scion-hub.assertRelayExtraEnv",
			file:       "deploy/helm/scion-hub/templates/_helpers.tpl",
			defineName: "scion-hub.assertRelayExtraEnv",
			protectedSection: []string{
				"server.database.",
				"server.oidc.",
				"server.oidc_login.",
				"server.secrets.",
				"server.relay.",
			},
		},
		{
			name:       "scion-relay.assertExtraEnv",
			file:       "deploy/helm/scion-relay/templates/_helpers.tpl",
			defineName: "scion-relay.assertExtraEnv",
			protectedSection: []string{
				"server.database.",
				"server.oidc.",
				"server.oidc_login.",
				"server.secrets.",
				"server.relay.",
			},
		},
	}

	regexMatchRe := regexp.MustCompile(`regexMatch\s+"(\^SCION_SERVER_[^"]+)"\s+\(upper\s+\$name\)`)
	entries := config.ServerEnvEntries()

	for _, g := range guards {
		t.Run(g.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(g.file)))
			if err != nil {
				t.Fatalf("read %s: %v", g.file, err)
			}
			body := extractHelmDefineBlock(t, string(data), g.defineName)
			m := regexMatchRe.FindStringSubmatch(body)
			if m == nil {
				t.Fatalf("%s (%s): could not find regexMatch \"^SCION_SERVER_...\" (upper $name)", g.defineName, g.file)
			}
			re, err := regexp.Compile(m[1])
			if err != nil {
				t.Fatalf("%s: invalid regex %q: %v", g.defineName, m[1], err)
			}

			seenSection := make(map[string]int, len(g.protectedSection))
			for _, e := range entries {
				matchedSection := ""
				for _, sec := range g.protectedSection {
					if strings.HasPrefix(e.Path, sec) {
						matchedSection = sec
						break
					}
				}
				if matchedSection == "" {
					continue
				}
				seenSection[matchedSection]++

				names := append([]string{e.Canonical}, e.Aliases...)
				for _, envName := range names {
					if !re.MatchString(strings.ToUpper(envName)) {
						t.Errorf("%s regex %q does not match %s (path %s)", g.name, m[1], envName, e.Path)
					}
				}
			}

			for _, sec := range g.protectedSection {
				if seenSection[sec] == 0 {
					t.Fatalf("no ServerEnvEntries matched protected section %q; test is vacuous", sec)
				}
			}

			// Positive twins: allowed variables outside protected sections must not match.
			for _, allowed := range []string{"SCION_SERVER_LOG_LEVEL", "SCION_SERVER_HUB_PORT", "CUSTOM_APP_FLAG"} {
				if re.MatchString(strings.ToUpper(allowed)) {
					t.Errorf("%s regex %q unexpectedly matched allowed env var %s", g.name, m[1], allowed)
				}
			}
		})
	}
}

func extractHelmDefineBlock(t *testing.T, content, defineName string) string {
	t.Helper()
	marker := `define "` + defineName + `"`
	idx := strings.Index(content, marker)
	if idx < 0 {
		t.Fatalf("define %q not found", defineName)
	}
	rest := content[idx:]
	// Stop at the next top-level define so we only inspect this helper.
	if next := strings.Index(rest[len(marker):], `{{- define "`); next >= 0 {
		return rest[:len(marker)+next]
	}
	return rest
}
