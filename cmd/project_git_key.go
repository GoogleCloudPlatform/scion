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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

// resolveProjectForGitKey returns the Hub client and resolved project ID for
// 'scion project git-key' subcommands. Overridden in tests.
var resolveProjectForGitKey = resolveLinkedProjectForSA

var projectGitKeyCmd = &cobra.Command{
	Use:   "git-key",
	Short: "Manage the project's dedicated Git SSH key and pinned host keys",
	Long: `Inspect and manage the dedicated Git SSH key and pinned known_hosts
entries for the current project on the Hub.

Private keys are never returned by the Hub or printed by the CLI.

Examples:
  scion project git-key show
  scion project git-key generate
  scion project git-key generate --rotate
  scion project git-key set --file ./deploy_key
  scion project git-key pin-host --scan git.example.com
  scion project git-key pin-host "git.example.com ssh-ed25519 AAAA..."
  scion project git-key remove`,
}

func printProjectGitSSHKey(out io.Writer, key *hubclient.ProjectGitSSHKey) {
	_, _ = fmt.Fprintf(out, "Project:      %s\n", singleLine(key.ProjectID))
	_, _ = fmt.Fprintf(out, "Key Type:     %s\n", singleLine(key.KeyType))
	_, _ = fmt.Fprintf(out, "Fingerprint:  %s\n", singleLine(key.Fingerprint))
	_, _ = fmt.Fprintf(out, "Version:      %d\n", key.Version)
	_, _ = fmt.Fprintf(out, "Created:      %s\n", key.CreatedAt.UTC().Format(time.RFC3339))
	if key.RotatedAt != nil {
		_, _ = fmt.Fprintf(out, "Rotated:      %s\n", key.RotatedAt.UTC().Format(time.RFC3339))
	}
	if key.KnownHostsSource != "" {
		_, _ = fmt.Fprintf(out, "Known Hosts:  %s\n", singleLine(key.KnownHostsSource))
	} else {
		_, _ = fmt.Fprintf(out, "Known Hosts:  bundled\n")
	}
	_, _ = fmt.Fprintf(out, "\nPublic Key:\n%s\n", singleLine(key.PublicKey))
	if key.KnownHosts != "" {
		_, _ = fmt.Fprintf(out, "\nPinned Known Hosts:\n%s\n", sanitizeMultiLine(key.KnownHosts))
	}
}

// sanitizeMultiLine strips control and Unicode bidi/format characters from each
// line while preserving newline boundaries.
func sanitizeMultiLine(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, line := range lines {
		lines[i] = singleLine(line)
	}
	return strings.Join(lines, "\n")
}

func init() {
	projectCmd.AddCommand(projectGitKeyCmd)
	projectGitKeyCmd.AddCommand(projectGitKeyShowCmd)
	projectGitKeyCmd.AddCommand(projectGitKeyGenerateCmd)
	projectGitKeyCmd.AddCommand(projectGitKeySetCmd)
	projectGitKeyCmd.AddCommand(projectGitKeyRemoveCmd)
	projectGitKeyCmd.AddCommand(projectGitKeyPinHostCmd)
}
