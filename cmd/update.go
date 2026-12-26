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
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/cliupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	updateCheck          bool
	updateDryRun         bool
	updateSource         string
	updateChannel        string
	updateVersion        string
	updateHubEndpoint    string
	updateAllowDowngrade bool
	updateRollback       bool
	updateYes            bool
	updateQuiet          bool
	updateForceReplace   bool
)

var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "Update the scion CLI binary",
	Long: `Check for, verify, and apply updates to the scion CLI binary from the
configured update source (default: github).

Configuration is read strictly from global ~/.scion/settings.yaml (cli.update.*)
and SCION_CLI_UPDATE_* environment variables; project .scion/settings.yaml is
ignored for update settings.

Use --check to inspect available updates without modifying the binary,
--dry-run to download and verify without replacing, or --rollback to restore
the previous binary.`,
	Args: cobra.NoArgs,
	RunE: runUpdate,
}

func validateUpdateFlags() error {
	if !updateRollback {
		return nil
	}
	var conflicting []string
	if updateCheck {
		conflicting = append(conflicting, "--check")
	}
	if updateDryRun {
		conflicting = append(conflicting, "--dry-run")
	}
	if updateSource != "" {
		conflicting = append(conflicting, "--source")
	}
	if updateChannel != "" {
		conflicting = append(conflicting, "--channel")
	}
	if updateVersion != "" {
		conflicting = append(conflicting, "--version")
	}
	if updateHubEndpoint != "" {
		conflicting = append(conflicting, "--hub-endpoint")
	}
	if updateAllowDowngrade {
		conflicting = append(conflicting, "--allow-downgrade")
	}
	if len(conflicting) > 0 {
		return fmt.Errorf("--rollback cannot be combined with %s", strings.Join(conflicting, ", "))
	}
	return nil
}

func runUpdate(cmd *cobra.Command, _ []string) error {
	if err := validateUpdateFlags(); err != nil {
		return err
	}

	globalCfg, warnings, err := config.LoadGlobalCLIUpdateConfig()
	if err != nil {
		return fmt.Errorf("load global cli.update settings: %w", err)
	}
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, cliupdate.StripControlChars(w))
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return fmt.Errorf("resolve global scion directory: %w", err)
	}
	updateDir := filepath.Join(globalDir, "update")

	if updateRollback {
		res, err := cliupdate.Rollback(cmd.Context(), cliupdate.UpdateOptions{
			CurrentVersion: version.Version,
			UpdateDir:      updateDir,
			ForceReplace:   updateForceReplace,
		})
		if err != nil {
			return err
		}
		res.Warnings = warnings
		return printUpdateResult(res)
	}

	cfg, err := cliupdate.ResolveConfig(
		version.Version,
		cliupdate.FlagOverrides{
			Source:  updateSource,
			Channel: updateChannel,
			Version: updateVersion,
		},
		os.Getenv,
		globalCfg,
	)
	if err != nil {
		return err
	}

	opts := cliupdate.UpdateOptions{
		CurrentVersion: version.Version,
		CurrentDate:    parseCurrentBuildDate(),
		Config:         cfg,
		UpdateDir:      updateDir,
		CheckOnly:      updateCheck,
		DryRun:         updateDryRun,
		AllowDowngrade: updateAllowDowngrade,
		Yes:            updateYes,
		ForceReplace:   updateForceReplace,
	}

	if cfg.Source == cliupdate.SourceHub {
		hubSrc, err := resolveUpdateHubSource(cfg, updateHubEndpoint)
		if err != nil {
			if updateCheck {
				_, _ = cliupdate.RecordCheckResult(updateDir, cfg.Source, nil, err, time.Now().UTC())
			}
			return err
		}
		opts.Source = hubSrc
	}

	runCtx := cmd.Context()
	isBackground := os.Getenv(envCLIUpdateBackground) != ""
	if isBackground && updateCheck {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, 2*time.Second)
		defer cancel()
	}

	if !updateYes && !isJSONOutput() && isInteractiveStdin() {
		opts.ConfirmDowngrade = func(current, target string) (bool, error) {
			return promptYesNo(fmt.Sprintf(
				"Downgrade scion from %s to %s? [y/N]: ",
				cliupdate.SanitizeVersionForDisplay(current),
				cliupdate.SanitizeVersionForDisplay(target),
			))
		}
		opts.ConfirmApply = func(current, target, source string) (bool, error) {
			return promptYesNo(fmt.Sprintf(
				"Update scion from %s to %s (source: %s)? [y/N]: ",
				cliupdate.SanitizeVersionForDisplay(current),
				cliupdate.SanitizeVersionForDisplay(target),
				source,
			))
		}
	}

	res, err := cliupdate.Run(runCtx, opts)
	if err != nil {
		if updateCheck {
			_, _ = cliupdate.RecordCheckResult(updateDir, cfg.Source, nil, err, time.Now().UTC())
		} else if isBackground && !updateDryRun {
			failedTag := cfg.Version
			if failedTag == "" {
				if cache, cerr := cliupdate.ReadCheckCache(updateDir); cerr == nil && cache != nil {
					failedTag = cache.LatestVersion
				}
			}
			_, _ = cliupdate.RecordAutoApplyFailure(updateDir, failedTag, err)
		}
		return err
	}
	if updateCheck {
		_, _ = cliupdate.RecordCheckResult(updateDir, cfg.Source, res, nil, time.Now().UTC())
	}
	res.Warnings = warnings
	return printUpdateResult(res)
}

func printUpdateResult(res *cliupdate.Result) error {
	if isJSONOutput() {
		return outputJSON(res)
	}
	if updateQuiet {
		return nil
	}
	cur := cliupdate.SanitizeVersionForDisplay(res.CurrentVersion)
	if cur == "" {
		cur = version.Short()
	}
	tgt := cliupdate.SanitizeVersionForDisplay(res.TargetVersion)

	switch res.Action {
	case "check":
		if res.UpdateAvailable {
			fmt.Printf("Update available: %s (current: %s, source: %s, channel: %s)\n", tgt, cur, res.Source, res.Channel)
			if res.ReleaseURL != "" {
				fmt.Printf("  %s\n", cliupdate.RedactURL(res.ReleaseURL))
			}
		} else {
			fmt.Printf("scion %s is up to date (source: %s, channel: %s).\n", cur, res.Source, res.Channel)
		}
	case "up-to-date":
		fmt.Printf("scion %s is already up to date (source: %s, channel: %s).\n", cur, res.Source, res.Channel)
	case "dry-run":
		fmt.Printf("Dry run succeeded: verified %s from %s (sha256: %s, signed: %t). No binary was modified.\n",
			tgt, res.Source, res.ArchiveSHA256, res.Signed)
	case "rollback":
		fmt.Printf("Rolled back scion from %s to %s.\n", cur, tgt)
	default:
		fmt.Printf("Updated scion from %s to %s (source: %s, verified: %s, signed: %t).\n",
			cur, tgt, res.Source, res.Verified, res.Signed)
	}
	return nil
}

func isInteractiveStdin() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

func parseCurrentBuildDate() time.Time {
	if t, err := time.Parse(time.RFC3339, version.GetBuildTime()); err == nil {
		return t
	}
	return time.Time{}
}

func promptYesNo(prompt string) (bool, error) {
	fmt.Fprint(os.Stderr, prompt)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return false, err
	}
	ans := strings.TrimSpace(strings.ToLower(line))
	return ans == "y" || ans == "yes", nil
}

func init() {
	rootCmd.AddCommand(updateCmd)
	updateCmd.Flags().BoolVar(&updateCheck, "check", false, "Check configured source without modifying the binary")
	updateCmd.Flags().BoolVar(&updateDryRun, "dry-run", false, "Download and verify without replacing the binary")
	updateCmd.Flags().StringVar(&updateSource, "source", "", "Override update source (github, hub, custom_url)")
	updateCmd.Flags().StringVar(&updateChannel, "channel", "", "Override release channel (stable, preview, nightly)")
	updateCmd.Flags().StringVar(&updateVersion, "version", "", "Target a specific release tag")
	updateCmd.Flags().StringVar(&updateHubEndpoint, "hub-endpoint", "", "Override Hub endpoint URL or nickname when source is hub")
	updateCmd.Flags().BoolVar(&updateAllowDowngrade, "allow-downgrade", false, "Permit installing a version older than the current binary")
	updateCmd.Flags().BoolVar(&updateRollback, "rollback", false, "Restore the previous binary from backup")
	updateCmd.Flags().BoolVarP(&updateYes, "yes", "y", false, "Skip interactive confirmation (never bypasses --allow-downgrade)")
	updateCmd.Flags().BoolVarP(&updateQuiet, "quiet", "q", false, "Suppress non-error output")
	updateCmd.Flags().BoolVar(&updateForceReplace, "force-replace", false, "Bypass package-manager installation guard")

	for _, flag := range []string{"check", "dry-run", "source", "channel", "version", "hub-endpoint", "allow-downgrade"} {
		updateCmd.MarkFlagsMutuallyExclusive("rollback", flag)
	}
}
