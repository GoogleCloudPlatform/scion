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
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

const (
	defaultJiraTokenCachePath = "/tmp/.scion-jira-token"
	jiraTokenRefreshMargin    = 5 * time.Minute
)

// jiraTokenCachePath and jiraTokenNow are overridable in unit tests.
var (
	jiraTokenCachePath = defaultJiraTokenCachePath
	jiraTokenNow       = time.Now
)

type jiraTokenCacheEntry struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	CloudID   string `json:"cloud_id,omitempty"`
	APIBase   string `json:"api_base,omitempty"`
}

var jiraCmd = &cobra.Command{
	Use:   "jira",
	Short: "Interact with Hub-managed Jira Cloud credentials",
}

var jiraTokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Print a fresh Jira Cloud bearer token to stdout",
	Long: `Prints a fresh Jira Cloud OAuth bearer token to stdout for REST API calls.

The token is cached at /tmp/.scion-jira-token (mode 0600) and automatically
refreshed from the Hub when fewer than 5 minutes remain before expiry.

Example:
  curl -H "Authorization: Bearer $(sciontool jira token)" \
    "$SCION_JIRA_API_BASE/rest/api/3/issue/ENG-1"`,
	RunE: runJiraToken,
}

func init() {
	jiraCmd.AddCommand(jiraTokenCmd)
	rootCmd.AddCommand(jiraCmd)
}

func runJiraToken(cmd *cobra.Command, args []string) error {
	token, err := getJiraToken(cmd.Context(), jiraTokenCachePath, jiraTokenNow, func(ctx context.Context) (*hub.JiraTokenResponse, time.Time, error) {
		hubClient := hub.NewClient()
		if hubClient == nil || !hubClient.IsConfigured() {
			return nil, time.Time{}, fmt.Errorf("hub client not configured (is SCION_HUB_ENDPOINT set?)")
		}
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return hubClient.RefreshJiraToken(reqCtx)
	})
	if err != nil {
		return err
	}
	// Raw token only — no extra logs or banners on stdout so command
	// substitution like $(sciontool jira token) works cleanly.
	_, err = fmt.Fprint(cmd.OutOrStdout(), token)
	return err
}

type jiraTokenFetchFn func(ctx context.Context) (*hub.JiraTokenResponse, time.Time, error)

func getJiraToken(ctx context.Context, cachePath string, nowFn func() time.Time, fetch jiraTokenFetchFn) (string, error) {
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	if cached, ok := readValidJiraTokenCache(cachePath, now); ok {
		return cached, nil
	}

	resp, expiresAt, err := fetch(ctx)
	if err != nil {
		return "", err
	}
	if resp == nil || strings.TrimSpace(resp.Token) == "" {
		return "", fmt.Errorf("hub returned an empty Jira token")
	}

	entry := jiraTokenCacheEntry{
		Token:     resp.Token,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		CloudID:   resp.CloudID,
		APIBase:   resp.APIBase,
	}
	_ = writeJiraTokenCache(cachePath, entry)
	return resp.Token, nil
}

func readValidJiraTokenCache(cachePath string, now time.Time) (string, bool) {
	if cachePath == "" {
		return "", false
	}
	data, err := os.ReadFile(cachePath)
	if err != nil || len(data) == 0 {
		return "", false
	}
	var entry jiraTokenCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return "", false
	}
	if strings.TrimSpace(entry.Token) == "" {
		return "", false
	}
	expiresAt, err := time.Parse(time.RFC3339, entry.ExpiresAt)
	if err != nil {
		return "", false
	}
	if expiresAt.Sub(now) < jiraTokenRefreshMargin {
		return "", false
	}
	return entry.Token, true
}

func writeJiraTokenCache(cachePath string, entry jiraTokenCacheEntry) error {
	if cachePath == "" {
		return nil
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	dir := filepath.Dir(cachePath)
	// os.CreateTemp creates the file with O_RDWR|O_CREATE|O_EXCL and mode 0600,
	// avoiding any window where the token file is world-readable.
	tmp, err := os.CreateTemp(dir, ".scion-jira-token-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
