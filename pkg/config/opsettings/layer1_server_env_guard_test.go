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
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

var serverEnvTokenRe = regexp.MustCompile(`\bSCION_SERVER_[A-Z0-9_]+\b`)

// layer1ServerEnvGuardAllowlist documents the explicit, audited exceptions
// where a non-test file under scripts/, deploy/, or docs-site/ may mention a
// Layer-1 SCION_SERVER_* variable name (for example, broker-only
// SCION_SERVER_HUB_ENDPOINT, Helm validation messages rejecting retired
// maintenance variables, or docs explaining startup rejection / migration).
//
// Keyed by repo-relative slash path -> set of allowed Layer-1 variable names.
var layer1ServerEnvGuardAllowlist = map[string]map[string]bool{
	// Helm chart: fail() messages rejecting removed hub.adminMode / hub.maintenanceMessage.
	"deploy/helm/scion-hub/templates/configmap-env.yaml": {
		"SCION_SERVER_ADMIN_MODE":          true,
		"SCION_SERVER_MAINTENANCE_MESSAGE": true,
	},
	// Helm chart: historical template comments documenting removed maintenance vars and argv reservation.
	"deploy/helm/scion-hub/templates/_helpers.tpl": {
		"SCION_SERVER_ADMIN_MODE":          true,
		"SCION_SERVER_HUB_ENDPOINT":        true,
		"SCION_SERVER_MAINTENANCE_MESSAGE": true,
	},
	// Helm chart verify script: historical assertion-count changelog comment for Phase 2 removal.
	"deploy/helm/scion-hub/hack/verify.sh": {
		"SCION_SERVER_ADMIN_MODE":          true,
		"SCION_SERVER_MAINTENANCE_MESSAGE": true,
	},
	// Docs: standalone MCP container (no Hub/DB) uses SCION_SERVER_MCP_PUBLICURL.
	"docs-site/src/content/docs/hosted/ha/mcp-standalone.md": {
		"SCION_SERVER_MCP_PUBLICURL": true,
	},
	// Docs: broker-only SCION_SERVER_HUB_ENDPOINT exception + verbatim deprecation warning quote.
	"docs-site/src/content/docs/hosted/user/multiple-hubs.md": {
		"SCION_SERVER_HUB_ENDPOINT": true,
	},
	// Docs: explicit rejection & broker-only exception notes for public_url / hub_endpoint.
	"docs-site/src/content/docs/reference/admin-settings.md": {
		"SCION_SERVER_HUB_ENDPOINT":  true,
		"SCION_SERVER_HUB_PUBLICURL": true,
	},
	// Docs: broker-only SCION_SERVER_HUB_ENDPOINT exception + verbatim deprecation warning quote.
	"docs-site/src/content/docs/reference/server-config.md": {
		"SCION_SERVER_HUB_ENDPOINT": true,
	},
	// Docs: explicit fail-fast startup rejection examples and broker-only exception.
	"docs-site/src/content/docs/reference/settings-precedence.md": {
		"SCION_SERVER_ADMIN_MODE":          true,
		"SCION_SERVER_HUB_ENDPOINT":        true,
		"SCION_SERVER_MAINTENANCE_MESSAGE": true,
		"SCION_SERVER_PROFILES_":           true,
		"SCION_SERVER_TELEMETRY_ENFORCED":  true,
	},
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repo root (go.mod) from %s", dir)
		}
		dir = parent
	}
}

func isGuardSkippedDir(rel string, name string) bool {
	switch name {
	case ".git", "node_modules", ".astro", "dist", "public", "test", "tests", "testdata":
		return true
	}
	switch rel {
	case "docs-site/src/content/docs/release-notes",
		"docs-site/src/content/docs/changelog":
		return true
	}
	return false
}

func isGuardSkippedFile(rel string, name string) bool {
	// Skip historical release notes index/archive files.
	switch rel {
	case "docs-site/src/content/docs/release-notes.md",
		"docs-site/src/content/docs/release-notes-archive.md":
		return true
	}
	// Skip test files.
	if strings.HasSuffix(name, "_test.go") ||
		strings.HasSuffix(name, ".test.ts") ||
		strings.HasSuffix(name, ".test.js") ||
		strings.HasSuffix(name, ".test.mjs") ||
		strings.HasSuffix(name, ".spec.ts") ||
		strings.HasSuffix(name, ".spec.js") {
		return true
	}
	// Skip binary/media assets.
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico",
		".woff", ".woff2", ".ttf", ".eot", ".pdf", ".tar", ".gz", ".zip":
		return true
	}
	return false
}

// TestNoLayer1ServerEnvInScriptsDeployAndDocs guards against reintroducing
// Layer-1 SCION_SERVER_* environment variables in non-test files under
// scripts/, deploy/, and docs-site/.
//
// Layer-1 classification is derived dynamically from the live env table and
// opsettings registry via config.Layer1ServerEnv (covering canonical names,
// aliases, SeedExcludedKeys, layer1DirectServerEnv, inertLayer1ServerEnvPaths,
// and map-section residue).
func TestNoLayer1ServerEnvInScriptsDeployAndDocs(t *testing.T) {
	root := findRepoRoot(t)

	// Sanity-check that the live classifier catches representative Layer-1
	// categories and does not flag Layer-0 variables.
	for _, mustFlag := range []string{
		"SCION_SERVER_HUB_ADMINEMAILS",
		"SCION_SERVER_HUB_ADMIN_EMAILS",
		"SCION_SERVER_HUB_ENDPOINT",
		"SCION_SERVER_HUB_PUBLICURL",
		"SCION_SERVER_ADMIN_MODE",
		"SCION_SERVER_MAINTENANCE_MESSAGE",
		"SCION_SERVER_TELEMETRY_ENFORCED",
		"SCION_SERVER_HARNESSCONFIGS_DEFAULT_IMAGE",
	} {
		if vs := config.Layer1ServerEnv([]string{mustFlag + "=1"}, opsettings.IsLayer1Key, opsettings.IsSeedableKey); len(vs) == 0 {
			t.Fatalf("sanity check failed: expected %s to be classified as Layer-1", mustFlag)
		}
	}
	for _, mustAllow := range []string{
		"SCION_SERVER_BASE_URL",
		"SCION_SERVER_DATABASE_URL",
		"SCION_SERVER_SESSION_SECRET",
	} {
		if vs := config.Layer1ServerEnv([]string{mustAllow + "=1"}, opsettings.IsLayer1Key, opsettings.IsSeedableKey); len(vs) != 0 {
			t.Fatalf("sanity check failed: expected Layer-0 %s not to be classified as Layer-1, got %+v", mustAllow, vs)
		}
	}

	// Cache token classification results so each distinct SCION_SERVER_* token
	// is classified once.
	classCache := map[string]*config.Layer1EnvViolation{}
	classify := func(token string) *config.Layer1EnvViolation {
		if v, ok := classCache[token]; ok {
			return v
		}
		vs := config.Layer1ServerEnv([]string{token + "=1"}, opsettings.IsLayer1Key, opsettings.IsSeedableKey)
		if len(vs) == 0 {
			classCache[token] = nil
			return nil
		}
		v := vs[0]
		classCache[token] = &v
		return &v
	}

	var failures []string
	roots := []string{"scripts", "deploy", "docs-site"}
	for _, scanRoot := range roots {
		absRoot := filepath.Join(root, scanRoot)
		if _, err := os.Stat(absRoot); os.IsNotExist(err) {
			t.Fatalf("expected scan root %s to exist", scanRoot)
		}
		err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if isGuardSkippedDir(rel, d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if isGuardSkippedFile(rel, d.Name()) {
				return nil
			}

			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()

			scanner := bufio.NewScanner(f)
			// Allow long lines (e.g., minified/generated files or long tables).
			scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			lineNo := 0
			for scanner.Scan() {
				lineNo++
				line := scanner.Text()
				if !strings.Contains(line, "SCION_SERVER_") {
					continue
				}
				for _, tok := range serverEnvTokenRe.FindAllString(line, -1) {
					v := classify(tok)
					if v == nil {
						continue
					}
					if allowed, ok := layer1ServerEnvGuardAllowlist[rel]; ok && allowed[tok] {
						continue
					}
					replacement := "Web UI / Admin API only"
					if v.SeedName != "" {
						replacement = "use " + v.SeedName
					}
					failures = append(failures,
						rel+":"+itoa(lineNo)+": forbidden Layer-1 env var "+tok+
							" (path="+v.Path+", "+replacement+")")
				}
			}
			return scanner.Err()
		})
		if err != nil {
			t.Fatalf("walk %s: %v", scanRoot, err)
		}
	}

	sort.Strings(failures)
	if len(failures) > 0 {
		t.Errorf("found %d Layer-1 SCION_SERVER_* reference(s) in scripts/, deploy/, or docs-site/:\n%s",
			len(failures), strings.Join(failures, "\n"))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
