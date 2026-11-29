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

package commands

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// credentialHelperCmd implements a git credential helper that returns fresh
// GitHub tokens. When GitHub App token refresh is enabled, it reads the token
// from the refreshable token file (written by the background refresh loop).
// If the token file is missing or stale, it attempts an on-demand refresh
// from the Hub.
//
// When git passes a repository path (via credential.<scope>.useHttpPath = true)
// that differs from the project's primary repo (api.EnvGitTokenRemote), the
// helper requests a lazy, HTTP-only extra_read token from the Hub without
// writing it to disk, env, or logs, falling back to the primary path on any
// other outcome.
//
// Usage in git config:
//
//	git config credential.helper '!sciontool credential-helper'
var credentialHelperCmd = &cobra.Command{
	Use:    "credential-helper",
	Short:  "Git credential helper for GitHub App tokens",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		if len(args) > 0 && args[0] != "get" {
			// store/erase are no-ops: this helper does not cache credentials.
			return
		}
		runCredentialHelperIO(cmd.InOrStdin(), cmd.OutOrStdout())
	},
}

func init() {
	rootCmd.AddCommand(credentialHelperCmd)
}

type gitCredentialRequest struct {
	Protocol string
	Host     string
	Path     string
}

// readGitCredentialRequest parses git's credential-helper stdin protocol
// (key=value lines terminated by an empty line or EOF).
func readGitCredentialRequest(r io.Reader) gitCredentialRequest {
	var req gitCredentialRequest
	if r == nil {
		return req
	}
	scanner := bufio.NewScanner(io.LimitReader(r, 16*1024))
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			break
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "protocol":
			req.Protocol = val
		case "host":
			req.Host = val
		case "path":
			req.Path = val
		}
	}
	return req
}

// parseCredentialOwnerRepo extracts "owner/name" from a git credential request
// path (e.g. "acme/shared-lib.git", "/acme/shared-lib", "Acme/Shared-Lib.GIT").
// Returns "" if the path is empty or not an owner/name pair.
func parseCredentialOwnerRepo(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return ""
	}
	owner, repo, ok := strings.Cut(p, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return ""
	}
	if len(repo) > 4 && strings.EqualFold(repo[len(repo)-4:], ".git") {
		repo = repo[:len(repo)-4]
	}
	if repo == "" {
		return ""
	}
	return owner + "/" + repo
}

const extraReadRefreshTimeout = 10 * time.Second

// primaryHostAndRepoFromRemote extracts host and "owner/name" from
// api.EnvGitTokenRemote using util.NormalizeGitRemote. Returns "", "" if unset
// or unparseable.
func primaryHostAndRepoFromRemote(tokenRemote string) (string, string) {
	norm := util.NormalizeGitRemote(tokenRemote)
	if norm == "" {
		return "", ""
	}
	host, path, ok := strings.Cut(norm, "/")
	if !ok || host == "" {
		return "", ""
	}
	return host, parseCredentialOwnerRepo(path)
}

func runCredentialHelperIO(in io.Reader, out io.Writer) {
	req := readGitCredentialRequest(in)

	// If GitHub App is not enabled, fall back to GITHUB_TOKEN env var
	if !hub.IsGitHubAppEnabled() {
		token := os.Getenv("GITHUB_TOKEN")
		if token != "" {
			_, _ = fmt.Fprintf(out, "username=oauth2\npassword=%s\n", token)
		}
		return
	}

	// Extra read-only repo path (M3.3 §3.4.5):
	// When git supplies a host matching the primary remote's host and a path
	// naming an owner/repo different from the project's primary repo, lazily
	// request an extra_read token over HTTP. Accept only when
	// purpose == "extra_read"; never persist to disk, env, or logs. On any
	// other outcome fall through to the primary token path.
	if reqRepo := parseCredentialOwnerRepo(req.Path); reqRepo != "" {
		primaryHost, primaryRepo := primaryHostAndRepoFromRemote(os.Getenv(api.EnvGitTokenRemote))
		hostMatches := primaryHost != "" && req.Host != "" && strings.EqualFold(req.Host, primaryHost)
		if hostMatches && (primaryRepo == "" || !strings.EqualFold(reqRepo, primaryRepo)) {
			hubClient := hub.NewClient()
			if hubClient != nil && hubClient.IsConfigured() {
				ctx, cancel := context.WithTimeout(context.Background(), extraReadRefreshTimeout)
				extraToken, err := hubClient.RefreshGitHubExtraReadToken(ctx, reqRepo)
				cancel()
				if err == nil && extraToken != "" {
					_, _ = fmt.Fprintf(out, "username=oauth2\npassword=%s\n", extraToken)
					return
				}
			}
		}
	}

	// Primary token path (unchanged).
	// Try reading from the token file first (fastest path)
	tokenPath := hub.GitHubTokenPath()
	token := hub.ReadGitHubTokenFile(tokenPath)

	// Check whether the cached token is expired. If so, discard it and
	// force an on-demand refresh from the Hub rather than returning a
	// stale token that will be rejected by GitHub.
	if token != "" && hub.IsGitHubTokenExpired(tokenPath) {
		log.Debug("credential-helper: cached token is expired, forcing on-demand refresh")
		token = ""
	}

	// If no valid token in file, try on-demand refresh from Hub
	if token == "" {
		hubClient := hub.NewClient()
		if hubClient != nil && hubClient.IsConfigured() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			newToken, newExpiry, err := hubClient.RefreshGitHubToken(ctx)
			if err != nil {
				log.Error("credential-helper: on-demand GitHub token refresh failed: %v", err)
			} else {
				token = newToken
				// Write the refreshed token and expiry to the file for future use.
				// Writing the expiry prevents the next credential-helper invocation
				// (git often calls twice per push) from redundantly refreshing.
				// The credential helper runs as the same user that will read
				// these files, so no ownership change is needed (uid/gid 0
				// leaves the files owned by the writing process, per
				// WriteGitHubTokenFile's contract).
				if writeErr := hub.WriteGitHubTokenFile(tokenPath, newToken, 0, 0); writeErr != nil {
					log.Error("credential-helper: failed to write token file: %v", writeErr)
				}
				if expiryErr := hub.WriteGitHubTokenExpiry(tokenPath, newExpiry, 0, 0); expiryErr != nil {
					log.Error("credential-helper: failed to write token expiry file: %v", expiryErr)
				}
				_ = os.Setenv("GITHUB_TOKEN", newToken)
				log.Debug("credential-helper: on-demand refresh succeeded, expires: %s", newExpiry.Format(time.RFC3339))
			}
		}
	}

	// Fall back to GITHUB_TOKEN env var if still empty
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}

	if token != "" {
		_, _ = fmt.Fprintf(out, "username=oauth2\npassword=%s\n", token)
	}
}
