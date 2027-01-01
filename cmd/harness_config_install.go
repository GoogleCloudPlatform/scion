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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/spf13/cobra"
)

var harnessConfigInstallCmd = &cobra.Command{
	Use:   "install <source>",
	Short: "Install a harness-config from a URL or local path",
	Long: `Downloads and installs a harness-config from a remote or local source.

Source can be:
  - A GitHub URL pointing to a directory containing config.yaml
  - A shorthand GitHub URL (github.com/org/repo/tree/main/path)
  - A file:// URL for a local directory
  - An rclone URI (:gcs:bucket/path)
  - An archive URL (.tgz, .zip)

For a GitHub URL the fetch authenticates with the first of these
environment variables that is set: GH_{OWNER}__{REPO}, GH_{OWNER}, then
GITHUB_TOKEN (OWNER and REPO uppercased, with "-" and "." as "_"). Other
sources are fetched without a credential.

The installed name is, in order of precedence: --name; the "name" field in
the source's config.yaml; its "harness" field; the source directory name.

Without --global the config is installed into the current project's scope
on the Hub; with
--global it is installed globally. If a harness-config with the same name
already exists in the target scope, install fails unless --force is given.

Examples:
  scion harness-config install https://github.com/org/repo/tree/main/harness-configs/my-config
  scion harness-config install github.com/org/repo/tree/main/harness-configs/custom-claude
  scion harness-config install file:///path/to/my-config
  scion harness-config install :gcs:my-bucket/harness-configs/prod-claude
  scion harness-config install --name my-claude --global https://github.com/org/repo/tree/main/custom`,
	Args: cobra.ExactArgs(1),
	RunE: runHarnessConfigInstall,
}

func runHarnessConfigInstall(cmd *cobra.Command, args []string) error {
	source := args[0]
	nameOverride, _ := cmd.Flags().GetString("name")
	force, _ := cmd.Flags().GetBool("force")

	localSourcePath, cleanup, err := resolveInstallSource(source)
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}

	hcDir, err := config.LoadHarnessConfigDir(localSourcePath)
	if err != nil {
		return fmt.Errorf("invalid harness-config source: %w", err)
	}

	name := nameOverride
	if name == "" {
		if hcDir.Config.Name != "" {
			name = hcDir.Config.Name
		} else if hcDir.Config.Harness != "" {
			name = hcDir.Config.Harness
		} else {
			name = deriveHarnessConfigName(source)
		}
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("invalid harness-config name %q; name cannot contain path components or separators", name)
	}

	hubCtx, err := requireHubForUpload(projectPath)
	if err != nil {
		return err
	}

	return installToHub(hubCtx, name, localSourcePath, hcDir.Config.Harness, installSourceURL(source), force)
}

func resolveInstallSource(source string) (localPath string, cleanup func(), err error) {
	if strings.HasPrefix(source, "file://") {
		localPath = strings.TrimPrefix(source, "file://")
		localPath, err = filepath.Abs(localPath)
		if err != nil {
			return "", nil, fmt.Errorf("failed to resolve file path: %w", err)
		}
		info, statErr := os.Stat(localPath)
		if statErr != nil {
			return "", nil, fmt.Errorf("source not found: %s", localPath)
		}
		if !info.IsDir() {
			return "", nil, fmt.Errorf("source is not a directory: %s", localPath)
		}
		return localPath, nil, nil
	}

	normalized := normalizeHarnessConfigSourceURL(source)
	if config.IsRemoteURI(normalized) {
		if err := config.ValidateRemoteURI(normalized); err != nil {
			return "", nil, fmt.Errorf("invalid remote source: %w", err)
		}

		fmt.Printf("Fetching remote source: %s\n", source)
		cachePath, fetchErr := config.FetchRemoteTemplateWithOptions(context.Background(), normalized, config.FetchOptions{
			SCMCredential:   remoteFetchCredential(normalized),
			PrivateCacheDir: true,
		})
		if fetchErr != nil {
			return "", nil, fmt.Errorf("failed to fetch remote source: %w", fetchErr)
		}
		return cachePath, func() { _ = os.RemoveAll(cachePath) }, nil
	}

	localPath, err = filepath.Abs(source)
	if err != nil {
		return "", nil, fmt.Errorf("failed to resolve source path: %w", err)
	}
	info, statErr := os.Stat(localPath)
	if statErr != nil {
		return "", nil, fmt.Errorf("source not found: %s", source)
	}
	if !info.IsDir() {
		return "", nil, fmt.Errorf("source is not a directory: %s", source)
	}
	return localPath, nil, nil
}

// normalizeHarnessConfigSourceURL normalizes a user-provided source URL.
// It prepends https:// for bare hostnames (e.g. "github.com/org/repo/..." or
// "gitlab.com/group/project/..."). A hostname never starts with ".", so
// "./dir", "../dir" and ".scion/dir" stay local paths, as does a path with a
// "github.com" directory further down.
func normalizeHarnessConfigSourceURL(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "file://") {
		return s
	}
	if !strings.HasPrefix(s, ":") && !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		host, _, hasPath := strings.Cut(s, "/")
		if strings.HasPrefix(s, "github.com") || hasPath && strings.Contains(host, ".") && !strings.HasPrefix(host, ".") {
			s = "https://" + s
		}
	}
	return s
}

// installSourceURL returns the source URL that 'harness-config install'
// records on the Hub as metadata: the normalized URL for a remote source, or
// "" for a local path or file:// URL.
func installSourceURL(source string) string {
	if strings.HasPrefix(strings.TrimSpace(source), "file://") {
		return ""
	}
	normalized := normalizeHarnessConfigSourceURL(source)
	if !config.IsRemoteURI(normalized) {
		return ""
	}
	return normalized
}

// installToHub creates or updates the named harness-config on the Hub from
// localPath, in the scope harnessConfigHubScope picks. sourceURL, when
// non-empty, is recorded as the config's source URL (metadata).
func installToHub(hubCtx *HubContext, name, localPath, harnessType, sourceURL string, force bool) error {
	PrintUsingHub(hubCtx.Endpoint)

	scope, scopeID, err := harnessConfigHubScope(hubCtx)
	if err != nil {
		return err
	}

	// --force semantics: refuse to replace an existing
	// config of the same name in the target scope unless --force is given.
	// syncHarnessConfigToHub itself always updates in place (that is what
	// 'sync' is for), so the check lives here in the install caller.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	existing, err := findHubHarnessConfig(ctx, hubCtx, name, scope, scopeID)
	cancel()
	if err != nil {
		return wrapHubError(fmt.Errorf("failed to check for existing harness-config: %w", err))
	}
	if existing != nil && !force {
		return fmt.Errorf("harness-config %q already exists on the Hub in scope %s (ID: %s); use --force to overwrite it",
			name, harnessConfigScopeLabel(scope, scopeID), existing.ID)
	}

	return syncHarnessConfigToHub(hubCtx, name, localPath, scope, scopeID, harnessType, sourceURL)
}

// deriveHarnessConfigName extracts a harness-config name from a source URL or
// path. It delegates to the shared config.DeriveResourceName so the CLI and the
// Hub import path use exactly one name-derivation rule.
func deriveHarnessConfigName(source string) string {
	return config.DeriveResourceName(source)
}

func init() {
	harnessConfigInstallCmd.Flags().String("name", "", "Override the installed harness-config name")
	harnessConfigInstallCmd.Flags().Bool("force", false, "Overwrite an existing harness-config with the same name in the target scope (local or Hub)")
}
