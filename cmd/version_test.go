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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type versionRoundTripper func(*http.Request) (*http.Response, error)

func (f versionRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func runVersionCommand() error {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	return versionCmd.RunE(cmd, nil)
}

func setVersionTestState(t *testing.T, currentVersion, format string) {
	t.Helper()

	originalVersion := version.Version
	originalCommit := version.Commit
	originalBuildTime := version.BuildTime
	originalFormat := outputFormat
	originalCheckUpdate := checkUpdate
	originalSource := versionUpdateSource
	originalHTTPClient := http.DefaultClient
	t.Cleanup(func() {
		version.Version = originalVersion
		version.Commit = originalCommit
		version.BuildTime = originalBuildTime
		outputFormat = originalFormat
		checkUpdate = originalCheckUpdate
		versionUpdateSource = originalSource
		http.DefaultClient = originalHTTPClient
	})

	version.Version = currentVersion
	version.Commit = "abc123456789"
	version.BuildTime = "2026-09-15T00:00:00Z"
	outputFormat = format
	checkUpdate = true
	versionUpdateSource = ""
	t.Setenv("SCION_CLI_MODE", "agent")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SCION_CLI_UPDATE_SOURCE", "")
	t.Setenv("SCION_CLI_UPDATE_CHANNEL", "")
	t.Setenv("SCION_CLI_UPDATE_PIN", "")
	t.Setenv("SCION_CLI_UPDATE_GITHUB_REPO", "")
}

func TestVersionCheckFlag(t *testing.T) {
	flag := versionCmd.Flags().Lookup("check")
	require.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)
	assert.Equal(t, "Check for available updates", flag.Usage)
}

func TestVersionCheckJSONIncludesUpdateInfo(t *testing.T) {
	setVersionTestState(t, "v0.3.0-preview.2", "json")
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body: io.NopCloser(strings.NewReader(`{
				"channels": {
					"preview": {
						"version": "v0.3.0-preview.3",
						"url": "https://github.com/GoogleCloudPlatform/scion/releases/tag/v0.3.0-preview.3"
					}
				}
			}`)),
		}, nil
	})}

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	assert.Equal(t, "github", result["source"])
	assert.Equal(t, "preview", result["channel"])
	assert.Equal(t, true, result["updateAvailable"])
	assert.Equal(t, "v0.3.0-preview.3", result["latestVersion"])
	assert.Equal(t, "https://github.com/GoogleCloudPlatform/scion/releases/tag/v0.3.0-preview.3", result["releaseUrl"])
}

func TestVersionCheckTextReportsAvailableUpdate(t *testing.T) {
	setVersionTestState(t, "v0.3.0-preview.2", "")
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"channels":{"preview":{"version":"v0.3.0-preview.3","url":"https://github.com/GoogleCloudPlatform/scion/releases/tag/v0.3.0-preview.3"}}}`)),
		}, nil
	})}

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	assert.Equal(t, "scion v0.3.0-preview.2 (commit abc12345)\n\nUpdate available: v0.3.0-preview.3 (source: github)\n  https://github.com/GoogleCloudPlatform/scion/releases/tag/v0.3.0-preview.3\n", output)
}

func TestVersionCheckTextReportsLatestVersion(t *testing.T) {
	setVersionTestState(t, "v0.3.0-preview.3", "")
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(`{"channels":{"preview":{"version":"v0.3.0-preview.3"}}}`)),
		}, nil
	})}

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	assert.Equal(t, "scion v0.3.0-preview.3 (commit abc12345)\n\nYou are running the latest preview version (source: github).\n", output)
}

func TestVersionCheckTextReportsErrorToStderr(t *testing.T) {
	setVersionTestState(t, "v1.0.0", "")
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network unavailable")
	})}

	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			require.NoError(t, runVersionCommand())
		})
	})

	assert.Equal(t, "scion v1.0.0 (commit abc12345)\n", stdout)
	assert.Contains(t, stderr, "Could not check for updates: github source: fetch release manifest")
	assert.Contains(t, stderr, "network unavailable")
}

func TestVersionCheckJSONReportsError(t *testing.T) {
	setVersionTestState(t, "v1.0.0", "json")
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network unavailable")
	})}

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	assert.Contains(t, result["updateError"], "network unavailable")
	assert.NotContains(t, result, "updateAvailable")
}

func TestVersionCheckDevBuildSkipsUpdateOutput(t *testing.T) {
	setVersionTestState(t, "", "")
	http.DefaultClient = &http.Client{Transport: versionRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("development build should not fetch the release manifest")
		return nil, nil
	})}

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	assert.Equal(t, "scion dev (commit abc12345)\n\nUpdate checking is not supported for development or unknown builds.\n", output)
}

func TestVersionJSONGitBuildFallback(t *testing.T) {
	setVersionTestState(t, "", "json")
	checkUpdate = false
	version.Commit = ""
	version.BuildTime = ""

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	assert.Equal(t, "", result["version"])
	assert.Equal(t, version.GetCommit(), result["commit"])
	assert.NotEmpty(t, result["commit"])
	assert.Equal(t, version.GetBuildTime(), result["buildTime"])
	assert.NotEmpty(t, result["buildTime"])
	assert.Equal(t, version.Short(), result["short"])

	var rootResult map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(formatRootVersionOutput()), &rootResult))
	assert.Equal(t, result, rootResult)
}

func TestVersionJSONGitBuildWithCommitLDFlag(t *testing.T) {
	setVersionTestState(t, "", "json")
	checkUpdate = false
	const fullCommit = "0123456789abcdef0123456789abcdef01234567"
	version.Commit = fullCommit

	output := captureStdout(t, func() {
		require.NoError(t, runVersionCommand())
	})

	var result map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	assert.Equal(t, "", result["version"])
	assert.Equal(t, fullCommit, result["commit"])
	assert.Equal(t, "01234567", result["short"])
}
