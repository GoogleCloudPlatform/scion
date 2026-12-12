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
	"io"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/service"
	"github.com/spf13/cobra"
)

var (
	serverInstallRenderFlags serverServiceRenderFlags
	serverInstallPrint       bool
	serverInstallDryRun      bool
)

func runServerInstall(cmd *cobra.Command, _ []string) error {
	var out io.Writer = os.Stdout
	var errOut io.Writer = os.Stderr
	if cmd != nil {
		out = cmd.OutOrStdout()
		errOut = cmd.ErrOrStderr()
	}

	flags := serverInstallRenderFlags

	spec, err := flags.buildSpec(cmd, "", errOut)
	if err != nil {
		return err
	}

	content, err := service.Render(spec)
	if err != nil {
		return err
	}
	if isJSONOutput() {
		unitPath, _ := service.UnitPath(spec)
		return writeJSONTo(out, servicePrintOutput{
			Type:    spec.Format,
			Path:    unitPath,
			Content: content,
		})
	}
	_, _ = fmt.Fprint(out, content)

	if !serverInstallPrint && !serverInstallDryRun {
		printInstallHints(errOut, spec)
	}
	return nil
}

func printInstallHints(errOut io.Writer, spec service.Spec) {
	_, _ = fmt.Fprintln(errOut)
	switch spec.Format {
	case service.FormatSystemd:
		unit := spec.EffectiveUnitName()
		_, _ = fmt.Fprintln(errOut, "To install as a systemd user service (recommended):")
		_, _ = fmt.Fprintln(errOut, "  scion server service install --enable --start")
		_, _ = fmt.Fprintln(errOut)
		_, _ = fmt.Fprintln(errOut, "Or install manually:")
		_, _ = fmt.Fprintln(errOut, "  mkdir -p ~/.config/systemd/user")
		_, _ = fmt.Fprintf(errOut, "  scion server install > ~/.config/systemd/user/%s.service\n", unit)
		_, _ = fmt.Fprintf(errOut, "  chmod 600 ~/.config/systemd/user/%s.service\n", unit)
		_, _ = fmt.Fprintln(errOut, "  systemctl --user daemon-reload")
		_, _ = fmt.Fprintf(errOut, "  systemctl --user enable --now %s.service\n", unit)
	case service.FormatLaunchd:
		label := spec.EffectiveLabel()
		_, _ = fmt.Fprintln(errOut, "To install as a launchd user agent (recommended):")
		_, _ = fmt.Fprintln(errOut, "  scion server service install --enable --start")
		_, _ = fmt.Fprintln(errOut)
		_, _ = fmt.Fprintln(errOut, "Or install manually:")
		_, _ = fmt.Fprintln(errOut, "  mkdir -p ~/Library/LaunchAgents")
		_, _ = fmt.Fprintf(errOut, "  scion server install > ~/Library/LaunchAgents/%s.plist\n", label)
		_, _ = fmt.Fprintf(errOut, "  chmod 600 ~/Library/LaunchAgents/%s.plist\n", label)
		_, _ = fmt.Fprintf(errOut, "  launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/%s.plist\n", label)
	}
}

func generateSystemdUnit(executable string, hosted bool) error {
	homeDir, _ := serviceUserHomeDir()
	spec := service.Spec{
		Format:     service.FormatSystemd,
		Executable: executable,
		Hosted:     hosted,
		HomeDir:    homeDir,
	}
	unit, err := service.Render(spec)
	if err != nil {
		return err
	}
	fmt.Print(unit)
	printInstallHints(os.Stderr, spec)
	return nil
}

func generateLaunchdPlist(executable string, hosted bool) error {
	homeDir, _ := serviceUserHomeDir()
	spec := service.Spec{
		Format:     service.FormatLaunchd,
		Executable: executable,
		Hosted:     hosted,
		HomeDir:    homeDir,
	}
	plist, err := service.Render(spec)
	if err != nil {
		return err
	}
	fmt.Print(plist)
	printInstallHints(os.Stderr, spec)
	return nil
}
