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

	"github.com/GoogleCloudPlatform/scion/pkg/cliupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"github.com/spf13/cobra"
)

var (
	checkUpdate         bool
	versionUpdateSource string
	versionHubEndpoint  string
)

// versionCmd represents the version command
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the version number of scion",
	Long:  `All software has versions. This is scion's`,
	RunE: func(cmd *cobra.Command, args []string) error {
		var (
			checkRes  *cliupdate.Result
			updateErr error
			devBuild  bool
		)
		if checkUpdate {
			globalCfg, warnings, cfgErr := config.LoadGlobalCLIUpdateConfig()
			for _, w := range warnings {
				fmt.Fprintln(os.Stderr, cliupdate.StripControlChars(w))
			}
			if cfgErr != nil {
				updateErr = cfgErr
			} else {
				effCfg, resolveErr := cliupdate.ResolveConfig(
					version.Version,
					cliupdate.FlagOverrides{Source: versionUpdateSource},
					os.Getenv,
					globalCfg,
				)
				if resolveErr != nil {
					updateErr = resolveErr
				} else if update.DetectChannel(version.Version) == "" && effCfg.Pin == "" && effCfg.Source == cliupdate.SourceGitHub {
					devBuild = true
					checkRes = &cliupdate.Result{
						Source:         effCfg.Source,
						CurrentVersion: version.Version,
					}
				} else {
					opts := cliupdate.UpdateOptions{
						CurrentVersion: version.Version,
						CurrentDate:    parseCurrentBuildDate(),
						Config:         effCfg,
						CheckOnly:      true,
					}
					if effCfg.Source == cliupdate.SourceHub {
						hubSrc, hubErr := resolveUpdateHubSource(effCfg, versionHubEndpoint)
						if hubErr != nil {
							updateErr = hubErr
						} else {
							opts.Source = hubSrc
						}
					}
					if updateErr == nil {
						checkRes, updateErr = cliupdate.Check(cmd.Context(), opts)
					}
				}
			}
		}

		if isJSONOutput() {
			result := versionJSONPayload()

			if checkUpdate {
				if updateErr != nil {
					result["updateError"] = cliupdate.StripControlChars(updateErr.Error())
				} else if checkRes != nil {
					result["source"] = checkRes.Source
					result["channel"] = checkRes.Channel
					result["updateAvailable"] = checkRes.UpdateAvailable
					result["latestVersion"] = cliupdate.SanitizeVersionForDisplay(checkRes.TargetVersion)
					result["releaseUrl"] = cliupdate.RedactURL(checkRes.ReleaseURL)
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
				fmt.Fprintf(os.Stderr, "\nCould not check for updates: %s\n", cliupdate.StripControlChars(updateErr.Error()))
			} else if devBuild {
				fmt.Println("\nUpdate checking is not supported for development or unknown builds.")
			} else if checkRes != nil && checkRes.UpdateAvailable {
				fmt.Printf("\nUpdate available: %s (source: %s)\n",
					cliupdate.SanitizeVersionForDisplay(checkRes.TargetVersion),
					checkRes.Source,
				)
				if checkRes.ReleaseURL != "" {
					fmt.Printf("  %s\n", cliupdate.RedactURL(checkRes.ReleaseURL))
				}
			} else if checkRes != nil && checkRes.Channel != "" {
				fmt.Printf("\nYou are running the latest %s version (source: %s).\n", checkRes.Channel, checkRes.Source)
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
	versionCmd.Flags().StringVar(&versionUpdateSource, "source", "", "Override update source for --check (github, hub, custom_url)")
	versionCmd.Flags().StringVar(&versionHubEndpoint, "hub-endpoint", "", "Override Hub endpoint URL or nickname when source is hub")

	rootCmd.Version = version.Get()
	cobra.AddTemplateFunc("scionVersionOutput", formatRootVersionOutput)
	rootCmd.SetVersionTemplate("{{scionVersionOutput}}")
}
