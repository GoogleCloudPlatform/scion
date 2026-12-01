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
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	projectGitKeyPinHostFile            string
	projectGitKeyPinHostScan            string
	projectGitKeyPinHostClear           bool
	projectGitKeyPinHostYes             bool
	projectGitKeyPinHostFingerprints    []string
	projectGitKeyPinHostExpectedVersion int
)

var projectGitKeyPinHostCmd = &cobra.Command{
	Use:   "pin-host [known_hosts_line]",
	Short: "Pin SSH known_hosts entries for the project's Git remote",
	Long: `Pin explicit SSH known_hosts entries for the current project's Git SSH key.
Provide a known_hosts line as an argument, read from --file, scan a remote host
with --scan <host[:port]> (displays SHA256 fingerprints and asks for confirmation;
for non-interactive use pass --yes together with --fingerprint SHA256:... to pin
only matching keys), or pass --clear to revert to bundled SaaS host keys.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, projectID, err := resolveProjectForGitKey()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitKeyPinHost(ctx, client.Projects(), projectID, args, cmd.InOrStdin(), cmd.OutOrStdout())
	},
}

func parseScanHostPort(raw string) (string, int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, fmt.Errorf("host is required")
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := raw[1 : len(raw)-1]
		if ip := net.ParseIP(inner); ip != nil && ip.To4() == nil {
			return inner, 22, nil
		}
	}
	if ip := net.ParseIP(raw); ip != nil && ip.To4() == nil {
		return raw, 22, nil
	}
	if strings.Contains(raw, ":") {
		host, portStr, err := net.SplitHostPort(raw)
		if err != nil {
			return "", 0, fmt.Errorf("invalid host[:port] %q: %w", raw, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return "", 0, fmt.Errorf("invalid port in %q", raw)
		}
		return host, port, nil
	}
	return raw, 22, nil
}

func runProjectGitKeyPinHost(ctx context.Context, projects hubclient.ProjectService, projectID string, args []string, in io.Reader, out io.Writer) error {
	modes := 0
	if len(args) > 0 {
		modes++
	}
	if projectGitKeyPinHostFile != "" {
		modes++
	}
	if projectGitKeyPinHostScan != "" {
		modes++
	}
	if projectGitKeyPinHostClear {
		modes++
	}
	if modes != 1 {
		return fmt.Errorf("specify exactly one of: a known_hosts line argument, --file, --scan, or --clear")
	}

	expectedVersion := projectGitKeyPinHostExpectedVersion
	if expectedVersion < 0 {
		return fmt.Errorf("--expected-version must be >= 0")
	}
	if expectedVersion == 0 {
		cur, err := projects.GetGitSSHKey(ctx, projectID)
		if err != nil {
			return wrapHubError(err)
		}
		expectedVersion = cur.Version
	}

	var knownHosts string
	var source string

	switch {
	case projectGitKeyPinHostClear:
		knownHosts = ""
		source = ""
	case len(args) > 0:
		knownHosts = args[0]
		source = "pinned"
	case projectGitKeyPinHostFile != "":
		raw, err := os.ReadFile(projectGitKeyPinHostFile)
		if err != nil {
			return fmt.Errorf("failed to read known_hosts file: %w", err)
		}
		knownHosts = string(raw)
		source = "pinned"
	case projectGitKeyPinHostScan != "":
		if projectGitKeyPinHostYes && len(projectGitKeyPinHostFingerprints) == 0 {
			return fmt.Errorf("--scan --yes requires --fingerprint SHA256:... matching a scanned host key")
		}
		host, port, err := parseScanHostPort(projectGitKeyPinHostScan)
		if err != nil {
			return err
		}
		scanResp, err := projects.ScanGitSSHKnownHosts(ctx, projectID, &hubclient.ScanProjectGitSSHKnownHostsRequest{
			Host: host,
			Port: port,
		})
		if err != nil {
			return wrapHubError(err)
		}
		if len(scanResp.Keys) == 0 {
			return fmt.Errorf("no SSH host keys returned for %s:%d", host, port)
		}
		selectedKeys := scanResp.Keys
		selectedKnownHosts := scanResp.KnownHosts
		if len(projectGitKeyPinHostFingerprints) > 0 {
			want := make(map[string]bool, len(projectGitKeyPinHostFingerprints))
			for _, fp := range projectGitKeyPinHostFingerprints {
				fp = strings.TrimSpace(fp)
				if fp != "" {
					want[fp] = false
				}
			}
			if len(want) == 0 {
				return fmt.Errorf("--fingerprint value must not be empty")
			}
			var matched []hubclient.ScannedSSHHostKey
			var matchedLines []string
			for _, k := range scanResp.Keys {
				if _, ok := want[k.Fingerprint]; ok {
					want[k.Fingerprint] = true
					matched = append(matched, k)
					matchedLines = append(matchedLines, k.KnownHostsLine)
				}
			}
			for fp, found := range want {
				if !found {
					return fmt.Errorf("scanned host keys for %s:%d did not include fingerprint %s", singleLine(scanResp.Host), scanResp.Port, singleLine(fp))
				}
			}
			selectedKeys = matched
			selectedKnownHosts = strings.Join(matchedLines, "\n")
		}
		_, _ = fmt.Fprintf(out, "Scanned SSH host keys for %s:%d:\n", singleLine(scanResp.Host), scanResp.Port)
		for _, k := range selectedKeys {
			_, _ = fmt.Fprintf(out, "  %-24s %s\n", singleLine(k.KeyType), singleLine(k.Fingerprint))
		}
		if !projectGitKeyPinHostYes {
			_, _ = fmt.Fprint(out, "Pin these host keys? [y/N]: ")
			reader := bufio.NewReader(in)
			answer, _ := reader.ReadString('\n')
			answer = strings.TrimSpace(strings.ToLower(answer))
			if answer != "y" && answer != "yes" {
				return fmt.Errorf("aborted: host keys were not pinned")
			}
		}
		knownHosts = selectedKnownHosts
		source = "scanned"
	}

	updated, err := projects.PutGitSSHKnownHosts(ctx, projectID, &hubclient.PutProjectGitSSHKnownHostsRequest{
		KnownHosts:      knownHosts,
		Source:          source,
		ExpectedVersion: expectedVersion,
	})
	if err != nil {
		return wrapHubError(err)
	}
	if isJSONOutput() {
		return outputJSON(updated)
	}
	if updated.KnownHosts == "" {
		_, _ = fmt.Fprintf(out, "Cleared pinned known_hosts for project %s (version %d; using bundled host keys).\n",
			singleLine(updated.ProjectID), updated.Version)
		return nil
	}
	_, _ = fmt.Fprintf(out, "Pinned known_hosts for project %s (version %d, source: %s):\n%s\n",
		singleLine(updated.ProjectID), updated.Version, singleLine(updated.KnownHostsSource), sanitizeMultiLine(updated.KnownHosts))
	return nil
}

func init() {
	projectGitKeyPinHostCmd.Flags().StringVarP(&projectGitKeyPinHostFile, "file", "f", "", "Read known_hosts lines from a file")
	projectGitKeyPinHostCmd.Flags().StringVar(&projectGitKeyPinHostScan, "scan", "", "Scan remote host[:port] via the Hub and confirm fingerprints before pinning")
	projectGitKeyPinHostCmd.Flags().BoolVar(&projectGitKeyPinHostClear, "clear", false, "Clear pinned known_hosts to revert to bundled SaaS host keys")
	projectGitKeyPinHostCmd.Flags().BoolVarP(&projectGitKeyPinHostYes, "yes", "y", false, "Skip interactive confirmation prompt when using --scan (requires --fingerprint)")
	projectGitKeyPinHostCmd.Flags().StringSliceVar(&projectGitKeyPinHostFingerprints, "fingerprint", nil, "Expected SHA256:... host key fingerprint(s) to match and pin when using --scan (required with --yes)")
	projectGitKeyPinHostCmd.Flags().IntVar(&projectGitKeyPinHostExpectedVersion, "expected-version", 0, "Expected current key version for optimistic concurrency (0 = read current)")
}
