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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

// MaxGlobalCLIUpdateSettingsBytes caps the size of settings files read for
// cli.update configuration (4 MiB).
const MaxGlobalCLIUpdateSettingsBytes int64 = 4 << 20

var cliUpdateGitHubRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

// ValidateCLIUpdateGitHubRepo validates cli.update.github_repo against the
// strict owner/name pattern (rejecting "..", leading "-", "%", query strings,
// fragments, and path separators beyond the single "/").
func ValidateCLIUpdateGitHubRepo(repo string) error {
	if repo == "" {
		return nil
	}
	if !cliUpdateGitHubRepoRE.MatchString(repo) || strings.Contains(repo, "..") {
		return fmt.Errorf("invalid cli.update.github_repo %q: must match owner/name without '..'", repo)
	}
	return nil
}

// ValidateCLIUpdatePin validates cli.update.pin as a release tag.
func ValidateCLIUpdatePin(pin string) error {
	if pin == "" {
		return nil
	}
	if !update.IsReleaseTag(pin) {
		return fmt.Errorf("invalid cli.update.pin %q: must be a valid release tag", pin)
	}
	return nil
}

// ValidateCLIUpdateRemoteURL validates a remote update URL.
// Remote URLs must use https:// (loopback http://127.0.0.1, http://localhost,
// or http://[::1] is permitted only when allowLoopbackHTTP is true), have an
// ASCII hostname without percent-encoding or IPv6 zone IDs, and have no URL
// userinfo (u.User == nil). Schemes such as file:// are always rejected.
func ValidateCLIUpdateRemoteURL(raw string, allowLoopbackHTTP bool) error {
	if raw == "" {
		return fmt.Errorf("empty update URL")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("update URL must not contain whitespace")
	}
	if idx := strings.Index(raw, "://"); idx >= 0 {
		authority := raw[idx+3:]
		if cut := strings.IndexAny(authority, "/?#"); cut >= 0 {
			authority = authority[:cut]
		}
		if strings.Contains(authority, "%") {
			return fmt.Errorf("update URL authority must not contain percent-encoding")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid update URL: malformed syntax")
	}
	if u.User != nil {
		return fmt.Errorf("update URL must not contain userinfo")
	}
	if strings.Contains(u.Host, "%") {
		return fmt.Errorf("update URL host must not contain percent-encoding or zone IDs")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("update URL must include a host")
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] < 0x20 || host[i] == 0x7f {
			return fmt.Errorf("update URL host must be ASCII")
		}
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		return nil
	case "http":
		if allowLoopbackHTTP && isLoopbackHost(host) {
			return nil
		}
		return fmt.Errorf("update URL must use https:// (got %q)", u.Scheme)
	default:
		return fmt.Errorf("unsupported update URL scheme %q (only https:// is allowed)", u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(host)
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

// LoadGlobalCLIUpdateConfig loads cli.update configuration exclusively from
// the global ~/.scion settings file (never LoadEffectiveSettings("")).
// The file is read with symlink refusal (O_NOFOLLOW / reparse-point refusal)
// and a 4 MiB size cap. If the current working directory is inside a project
// whose .scion/settings.{yaml,yml,json} defines cli.update keys, a warning is
// returned and the project values are completely ignored.
func LoadGlobalCLIUpdateConfig() (*V1CLIUpdateConfig, []string, error) {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return nil, nil, fmt.Errorf("resolving global settings directory: %w", err)
	}
	projectDir := ""
	if root, found := FindProjectRoot(); found {
		projectDir = root
	}
	return LoadGlobalCLIUpdateConfigFrom(globalDir, projectDir)
}

// LoadGlobalCLIUpdateConfigFrom loads cli.update configuration exclusively from
// globalDir using symlink-refusing, 4 MiB size-bounded reads. If projectDir is
// non-empty and distinct from globalDir, it checks whether projectDir's
// settings file contains any cli.update keys and emits a warning while ignoring
// them.
func LoadGlobalCLIUpdateConfigFrom(globalDir, projectDir string) (*V1CLIUpdateConfig, []string, error) {
	var warnings []string
	if projectDir != "" && !sameCleanPath(globalDir, projectDir) {
		if projectHasCLIUpdateKeys(projectDir) {
			warnings = append(warnings, fmt.Sprintf(
				"Warning: project settings in %s define cli.update keys; cli.update is global-only (~/.scion/settings.yaml) and project values are ignored",
				projectDir,
			))
		}
	}

	vs, err := loadGlobalSettingsStrict(globalDir)
	if err != nil {
		return nil, warnings, err
	}
	if vs == nil || vs.CLI == nil || vs.CLI.Update == nil {
		return &V1CLIUpdateConfig{}, warnings, nil
	}
	return vs.CLI.Update, warnings, nil
}

// loadGlobalSettingsStrict reads settings.{yaml,yml,json} from globalDir with
// symlink refusal (O_NOFOLLOW / no reparse points) and a 4 MiB size cap.
func loadGlobalSettingsStrict(globalDir string) (*VersionedSettings, error) {
	if globalDir == "" {
		return &VersionedSettings{}, nil
	}
	// Check anchor itself is not a symlink/reparse point before opening.
	if info, err := os.Lstat(globalDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &VersionedSettings{}, nil
		}
		return nil, fmt.Errorf("stat global settings dir: %w", err)
	} else if scionfs.IsSymlinkOrReparse(info.Mode()) {
		return nil, fmt.Errorf("refusing symlinked global settings dir %s: %w", globalDir, scionfs.ErrSymlink)
	}

	d, err := scionfs.Open(globalDir, scionfs.Options{
		Policy:       scionfs.PolicyProjectReadOnly,
		MaxReadBytes: MaxGlobalCLIUpdateSettingsBytes,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &VersionedSettings{}, nil
		}
		return nil, fmt.Errorf("open global settings dir: %w", err)
	}
	defer func() { _ = d.Close() }()

	candidates := []struct {
		name   string
		isJSON bool
	}{
		{"settings.yaml", false},
		{"settings.yml", false},
		{"settings.json", true},
	}

	for _, c := range candidates {
		info, statErr := d.Lstat(c.name)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat global %s: %w", c.name, statErr)
		}
		if scionfs.IsSymlinkOrReparse(info.Mode()) {
			return nil, fmt.Errorf("refusing symlinked global settings file %s: %w", filepath.Join(globalDir, c.name), scionfs.ErrSymlink)
		}
		data, readErr := d.ReadFile(c.name)
		if readErr != nil {
			return nil, fmt.Errorf("read global %s: %w", c.name, readErr)
		}
		var vs VersionedSettings
		if c.isJSON {
			if err := json.Unmarshal(data, &vs); err != nil {
				return nil, fmt.Errorf("parse global %s: %w", c.name, err)
			}
		} else {
			if err := unmarshalSettingsYAML(data, &vs); err != nil {
				return nil, fmt.Errorf("parse global %s: %w", c.name, err)
			}
		}
		return &vs, nil
	}
	return &VersionedSettings{}, nil
}

// projectHasCLIUpdateKeys safely inspects projectDir/settings.{yaml,yml,json}
// (symlink-refusing, 4 MiB bounded) and reports whether any cli.update key is
// present. Errors reading or parsing project settings are ignored because
// project values are never used for cli.update.
func projectHasCLIUpdateKeys(projectDir string) bool {
	d, err := scionfs.Open(projectDir, scionfs.Options{
		Policy:       scionfs.PolicyProjectReadOnly,
		MaxReadBytes: MaxGlobalCLIUpdateSettingsBytes,
	})
	if err != nil {
		return false
	}
	defer func() { _ = d.Close() }()

	for _, c := range []struct {
		name   string
		isJSON bool
	}{
		{"settings.yaml", false},
		{"settings.yml", false},
		{"settings.json", true},
	} {
		data, readErr := d.ReadFile(c.name)
		if readErr != nil {
			continue
		}
		var raw map[string]any
		if c.isJSON {
			if err := json.Unmarshal(data, &raw); err != nil {
				continue
			}
		} else {
			if err := unmarshalSettingsYAML(data, &raw); err != nil {
				continue
			}
		}
		for k, v := range raw {
			if !strings.EqualFold(k, "cli") {
				continue
			}
			cliMap, ok := v.(map[string]any)
			if !ok {
				continue
			}
			for ck := range cliMap {
				if strings.EqualFold(ck, "update") {
					return true
				}
			}
		}
	}
	return false
}

func sameCleanPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}
