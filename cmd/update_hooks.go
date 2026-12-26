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
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/cliupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const envCLIUpdateBackground = "SCION_CLI_UPDATE_BACKGROUND"

// passiveCheckSkippedCommands are top-level commands where passive update
// notices and background refreshes should not run.
var passiveCheckSkippedCommands = map[string]bool{
	"update":           true,
	"version":          true,
	"help":             true,
	"completion":       true,
	"__complete":       true,
	"__completeNoDesc": true,
	"server":           true,
	"runtime-broker":   true,
	"tunnel":           true,
	"ssh":              true,
	"ssh-config":       true,
	"vscode":           true,
}

var skewObserveOnce sync.Once

// observeHubResponseHeaders inspects X-Scion-Hub-Version and
// X-Scion-CLI-Hosting on Hub API responses once per CLI invocation and emits
// throttled, ANSI-stripped warnings or the one-time Hub CLI hosting hint.
func observeHubResponseHeaders(resp *http.Response) {
	if resp == nil {
		return
	}
	hubVer := resp.Header.Get(apiclient.HeaderHubVersion)
	cliHosting := resp.Header.Get(apiclient.HeaderCLIHosting)
	if hubVer == "" && cliHosting == "" {
		return
	}
	if os.Getenv(envCLIUpdateBackground) != "" {
		return
	}
	skewObserveOnce.Do(func() {
		globalCfg, _, err := config.LoadGlobalCLIUpdateConfig()
		if err != nil {
			globalCfg = nil
		}
		effCfg, err := cliupdate.ResolveConfig(version.Version, cliupdate.FlagOverrides{}, os.Getenv, globalCfg)
		effSource := cliupdate.SourceGitHub
		if err == nil && effCfg != nil {
			effSource = effCfg.Source
		}
		updateDir := ""
		if globalDir, gerr := config.GetGlobalDir(); gerr == nil && globalDir != "" {
			updateDir = filepath.Join(globalDir, "update")
		}
		cliupdate.HandleSkewHeaders(cliupdate.SkewOptions{
			CLIVersion:       version.Short(),
			HubVersionHeader: hubVer,
			CLIHostingHeader: cliHosting,
			EffectiveSource:  effSource,
			UpdateDir:        updateDir,
			Interactive:      isInteractiveStderr(),
			IsJSON:           isJSONOutput(),
			IsAgentMode:      resolveMode() == ModeAgent,
			Stderr:           os.Stderr,
		})
	})
}

// runPassiveUpdateHook runs after a successful interactive human-mode command
// to display cached update notices, trigger a non-blocking background refresh
// when stale, or trigger opt-in background auto_apply.
func runPassiveUpdateHook(cmd *cobra.Command) {
	if cmd == nil || os.Getenv(envCLIUpdateBackground) != "" {
		return
	}
	if isNoWriteCommand(cmd) || resolveMode() == ModeAgent || isJSONOutput() {
		return
	}
	if passiveCheckSkippedCommands[topLevelName(cmd)] {
		return
	}
	if !isInteractiveStderr() {
		return
	}

	globalCfg, _, err := config.LoadGlobalCLIUpdateConfig()
	if err != nil {
		return
	}
	effCfg, err := cliupdate.ResolveConfig(version.Version, cliupdate.FlagOverrides{}, os.Getenv, globalCfg)
	if err != nil || effCfg == nil || !effCfg.AutoCheck {
		return
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil || globalDir == "" {
		return
	}
	updateDir := filepath.Join(globalDir, "update")
	targetPath, _ := cliupdate.ResolveExecutable()

	dec := cliupdate.EvaluatePassiveCheck(cliupdate.PassiveCheckOptions{
		CurrentVersion: version.Version,
		Config:         effCfg,
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
		GOOS:           runtime.GOOS,
		Interactive:    true,
		IsJSON:         false,
		IsAgentMode:    false,
	})

	if dec.Notice != "" {
		fmt.Fprintln(os.Stderr, dec.Notice)
	}
	if dec.SpawnRefresh {
		spawnDetachedUpdateSubprocess("update", "--check", "--quiet")
	} else if dec.SpawnAutoApply {
		spawnDetachedUpdateSubprocess("update", "--yes", "--quiet")
	}
}

// spawnDetachedUpdateSubprocess launches a non-blocking background scion
// subprocess with SCION_CLI_UPDATE_BACKGROUND=1 and stdio disconnected so it
// never delays command completion or pollutes terminal output.
func spawnDetachedUpdateSubprocess(args ...string) {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return
	}
	c := exec.Command(exe, args...)
	c.Env = append(os.Environ(), envCLIUpdateBackground+"=1")
	c.Stdin = nil
	c.Stdout = nil
	c.Stderr = nil
	configureBackgroundSubprocess(c)
	if err := c.Start(); err != nil {
		return
	}
	// Release immediately so the parent process exits without waiting.
	_ = c.Process.Release()
}

func isInteractiveStderr() bool {
	return term.IsTerminal(int(os.Stderr.Fd()))
}
