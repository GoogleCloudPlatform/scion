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
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"github.com/spf13/cobra"
)

var checkUpdate bool

// versionCmd represents the version command
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the version number of scion",
	Long:  `All software has versions. This is scion's`,
	RunE: func(cmd *cobra.Command, args []string) error {
		var (
			info      *update.UpdateInfo
			updateErr error
		)
		if checkUpdate {
			info, updateErr = update.CheckForUpdate(cmd.Context(), version.Version)
		}

		if isJSONOutput() {
			result := versionJSONPayload()

			if checkUpdate {
				if updateErr != nil {
					result["updateError"] = updateErr.Error()
				} else {
					result["channel"] = info.Channel
					result["updateAvailable"] = info.UpdateAvailable
					result["latestVersion"] = info.LatestVersion
					result["releaseUrl"] = info.ReleaseURL
				}
			}

			return outputJSON(result)
		}
		if resolveMode() != ModeAgent {
			fmt.Println(util.ColorFor(os.Stdout, util.GetBanner()))
		}
		fmt.Println(version.Get())

		if checkUpdate {
			if updateErr != nil {
				fmt.Fprintf(os.Stderr, "\nCould not check for updates: %v\n", updateErr)
			} else if info.UpdateAvailable {
				fmt.Printf("\nUpdate available: %s\n", info.LatestVersion)
				if info.ReleaseURL != "" {
					fmt.Printf("  %s\n", info.ReleaseURL)
				}
			} else if info.Channel != "" {
				fmt.Printf("\nYou are running the latest %s version.\n", info.Channel)
			} else {
				fmt.Println("\nUpdate checking is not supported for development or unknown builds.")
			}
		}

		return nil
	},
}

// versionJSONPayload builds the JSON document shared by
// `scion version --format json` and `scion --version --format json`.
// Version remains empty on Git builds (so callers like VerifyGitBuild can
// distinguish them from release tags), while Commit and BuildTime fall back
// to Go VCS build info / binary mtime when ldflags were not passed.
func versionJSONPayload() map[string]interface{} {
	return map[string]interface{}{
		"version":   version.Version,
		"commit":    version.GetCommit(),
		"buildTime": version.GetBuildTime(),
		"short":     version.Short(),
	}
}

// formatRootVersionOutput renders the output for `scion --version` so it
// matches `scion version` (supporting `--format json` and agent mode).
func formatRootVersionOutput() string {
	if isJSONOutput() {
		result := versionJSONPayload()
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err == nil {
			return buf.String()
		}
	}
	var b strings.Builder
	if resolveMode() != ModeAgent {
		b.WriteString(util.ColorFor(os.Stdout, util.GetBanner()))
		b.WriteByte('\n')
	}
	b.WriteString(version.Get())
	b.WriteByte('\n')
	return b.String()
}

func init() {
	rootCmd.AddCommand(versionCmd)
	versionCmd.Flags().BoolVar(&checkUpdate, "check", false, "Check for available updates")

	rootCmd.Version = version.Get()
	cobra.AddTemplateFunc("scionVersionOutput", formatRootVersionOutput)
	rootCmd.SetVersionTemplate("{{scionVersionOutput}}")
}
